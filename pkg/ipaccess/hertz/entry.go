// Package hertz 将开放与媒体服务的客户入口接到统一 IP 策略，内部路由不挂载本中间件。
package hertz

import (
	"bytes"
	"context"
	"fmt"
	"log"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/network"
	"github.com/sidchai/compkg/pkg/ipaccess"
	"github.com/spf13/viper"
)

const approvedHostKey = "ipaccess.approvedHost"

// ApprovedHost 只返回入口校验产生的目标 IP，供媒体服务组装同源地址。
func ApprovedHost(c *app.RequestContext) string {
	return c.GetString(approvedHostKey)
}

// MustMiddleware 在注册客户路由时解析配置。非法配置阻止启动，日志只保留开关状态和数量。
func MustMiddleware() app.HandlerFunc {
	v := viper.GetViper()
	enabled := v.GetBool("security.allowIpAccess")
	hosts := v.GetStringSlice("security.allowedIpHosts")
	// GetString 可能把错误类型（例如数组）转成空串，不能将误配当作长期授权。
	raw := v.Get("security.ipAccessExpiresAt")
	expiresAt, isString := raw.(string)
	if enabled && len(hosts) > 0 && raw != nil && !isString {
		panic("security.ipAccessExpiresAt 须为带引号的时间字符串或空字符串")
	}
	policy, err := ipaccess.New(enabled, hosts, expiresAt)
	if err != nil {
		panic(err)
	}
	proxies, err := parseProxies(v.GetStringSlice("security.trustedProxies"))
	if err != nil {
		panic(err)
	}
	log.Printf("客户入口 allowIpAccess=%t 生效=%t 设置截止时间=%t 目标数量=%d 可信代理数量=%d", enabled, policy.Active(time.Now()), policy.HasExpiry(), len(hosts), len(proxies))
	return middleware(policy, proxies)
}

// middleware 只决定入口是否可用，后续签名、JWT、企业范围和播放校验仍由原路由完成。
func middleware(policy ipaccess.Policy, proxies []netip.Prefix) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		now := time.Now()
		// 只认网关保留的 Host，不读 X-Forwarded-Host，也不将来源地址当作目的地址。
		host, ok := policy.Authorize(string(c.Request.Header.Host()), policy.Active(now) && verifiedHTTPS(c, proxies), now)
		if !ok {
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		if host != "" {
			c.Set(approvedHostKey, host)
		}
		c.Next(ctx)
	}
}

// verifiedHTTPS 仅可信 TCP 末跳可声明原始协议；回源 TLS 不代表客户使用了 HTTPS。
func verifiedHTTPS(c *app.RequestContext, proxies []netip.Prefix) bool {
	peer, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok || peer == nil {
		return false
	}
	addr := peer.AddrPort().Addr().Unmap()
	for _, p := range proxies {
		if !p.Contains(addr) {
			continue
		}
		real := c.Request.Header.PeekAll("X-Real-IP")
		if len(real) != 1 {
			return false
		}
		client, err := netip.ParseAddr(strings.TrimSpace(string(real[0])))
		if err != nil || client.Zone() != "" || client.Unmap().IsUnspecified() {
			return false
		}
		proto := c.Request.Header.PeekAll("X-Forwarded-Proto")
		return len(proto) == 1 && bytes.EqualFold(bytes.TrimSpace(proto[0]), []byte("https"))
	}
	conn, tls := c.GetConn().(network.ConnTLSer)
	return tls && conn.ConnectionState().HandshakeComplete
}

// parseProxies 可信代理属于来源策略，目标地址名单不能授予代理权限。
func parseProxies(entries []string) ([]netip.Prefix, error) {
	out := make([]netip.Prefix, 0, len(entries))
	for i, raw := range entries {
		s := strings.TrimSpace(raw)
		if ip, err := netip.ParseAddr(s); err == nil && ip.Zone() == "" && !ip.Unmap().IsUnspecified() && !ip.IsMulticast() {
			ip = ip.Unmap()
			out = append(out, netip.PrefixFrom(ip, ip.BitLen()))
			continue
		}
		p, err := netip.ParsePrefix(s)
		if err != nil || p.Bits() == 0 || p.Addr().Is4In6() || p.Addr().IsMulticast() || p.Addr().IsUnspecified() {
			return nil, fmt.Errorf("security.trustedProxies 第 %d 项须为可信 IP 或受限 CIDR", i+1)
		}
		out = append(out, p.Masked())
	}
	return out, nil
}
