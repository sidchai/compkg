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

// ApprovedHost 仅返回媒体目标名单中匹配的地址，不能用于回显客户 IP 或原始 Host。
func ApprovedHost(c *app.RequestContext) string {
	return c.GetString(approvedHostKey)
}

// MustOpenMiddleware 为开放服务校验客户出口。与媒体入口分开注册，避免遗漏媒体目标校验。
func MustOpenMiddleware() app.HandlerFunc {
	return mustMiddleware(false)
}

// MustMediaMiddleware 同时校验媒体对外地址，缺少任一名单时仅域名可用。
func MustMediaMiddleware() app.HandlerFunc {
	return mustMiddleware(true)
}

// mustMiddleware 在注册路由时解析配置，日志只保留开关和数量。
func mustMiddleware(media bool) app.HandlerFunc {
	v := viper.GetViper()
	enabled := v.GetBool("security.allowIpAccess")
	// Viper 会将字符串拆成列表，通配符须与管理端一样显式写成 YAML 数组。
	if value, ok := v.Get("security.allowedIpHosts").(string); enabled && ok && strings.TrimSpace(value) == "*" {
		panic(`security.allowedIpHosts 允许全部客户出口时须使用 ["*"]`)
	}
	clients := v.GetStringSlice("security.allowedIpHosts")
	// GetString 可能把错误类型（例如数组）转成空串，不能将误配当作长期授权。
	raw := v.Get("security.ipAccessExpiresAt")
	expiresAt, isString := raw.(string)
	if enabled && len(clients) > 0 && raw != nil && !isString {
		panic("security.ipAccessExpiresAt 须为带引号的时间字符串或空字符串")
	}
	var policy ipaccess.Policy
	var err error
	var targets []string
	if media {
		targets = v.GetStringSlice("security.allowedMediaIpHosts")
		policy, err = ipaccess.NewMedia(enabled, clients, targets, expiresAt)
	} else {
		policy, err = ipaccess.New(enabled, clients, expiresAt)
	}
	if err != nil {
		panic(err)
	}
	proxies, err := parseProxies(v.GetStringSlice("security.trustedProxies"))
	if err != nil {
		panic(err)
	}
	log.Printf("客户入口 allowIpAccess=%t 生效=%t 设置截止时间=%t 客户出口=%s 媒体目标数量=%d 可信代理数量=%d", enabled, policy.Active(time.Now()), policy.HasExpiry(), policy.ClientScope(), len(targets), len(proxies))
	return middleware(policy, proxies, media)
}

// middleware 只决定入口是否可用，后续签名、JWT、企业范围和播放校验仍由原路由完成。
func middleware(policy ipaccess.Policy, proxies []netip.Prefix, media bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		now := time.Now()
		var client netip.Addr
		var https bool
		if policy.Active(now) {
			client, https = verifiedSource(c, proxies)
		}
		host, ok := policy.Authorize(string(c.Request.Header.Host()), client, https, now)
		if !ok {
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		if media && host != "" {
			c.Set(approvedHostKey, host)
		}
		c.Next(ctx)
	}
}

// verifiedSource 直连只认 TCP 对端。仅可信末跳可覆盖客户地址和协议，缺失或多值均拒绝。
func verifiedSource(c *app.RequestContext, proxies []netip.Prefix) (netip.Addr, bool) {
	peer, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok || peer == nil {
		return netip.Addr{}, false
	}
	addr := peer.AddrPort().Addr().Unmap()
	for _, p := range proxies {
		if !p.Contains(addr) {
			continue
		}
		real := c.Request.Header.PeekAll("X-Real-IP")
		if len(real) != 1 {
			return netip.Addr{}, false
		}
		client, err := netip.ParseAddr(strings.TrimSpace(string(real[0])))
		if err != nil || client.Zone() != "" || client.Unmap().IsUnspecified() || client.Unmap().IsMulticast() {
			return netip.Addr{}, false
		}
		proto := c.Request.Header.PeekAll("X-Forwarded-Proto")
		return client.Unmap(), len(proto) == 1 && bytes.EqualFold(bytes.TrimSpace(proto[0]), []byte("https"))
	}
	conn, tls := c.GetConn().(network.ConnTLSer)
	return addr, tls && conn.ConnectionState().HandshakeComplete
}

// parseProxies 代理名单独立配置，客户出口名单不能授予代理权限。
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
