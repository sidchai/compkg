// Package hertz 将开放与媒体服务的客户入口接到统一 IP 策略，内部路由不挂载本中间件。
package hertz

import (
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

// MustOpenMiddleware 为开放服务校验客户出口。HTTP 和 HTTPS 均可进入，后续签名与票据校验不变。
func MustOpenMiddleware() app.HandlerFunc {
	return MustOpenRoutes().Customer
}

// MustMediaMiddleware 同时校验媒体对外地址，缺少任一名单时仅域名可用。
func MustMediaMiddleware() app.HandlerFunc {
	return MustMediaRoutes().Customer
}

// Routes 共用同一份出口配置，业务和公开探活在注册时分别绑定，不能由请求头选择。
type Routes struct {
	Customer app.HandlerFunc
	Probe    app.HandlerFunc
}

// MustOpenRoutes 一次性加载开放服务的客户和探活策略。
func MustOpenRoutes() Routes { return mustRoutes(false) }

// MustMediaRoutes 让媒体探活也使用已批准的媒体目标和端口。
func MustMediaRoutes() Routes { return mustRoutes(true) }

// mustRoutes 在注册路由时解析配置，日志只保留开关和数量。
func mustRoutes(media bool) Routes {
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
	return Routes{
		Customer: middleware(policy, proxies, media),
		Probe:    Probe(externalProbe(policy, proxies)),
	}
}

// middleware 只决定入口是否可用，后续签名、JWT、企业范围和播放校验仍由原路由完成。
func middleware(policy ipaccess.Policy, proxies []netip.Prefix, media bool) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		now := time.Now()
		var client netip.Addr
		var scheme ipaccess.Scheme
		if policy.Active(now) {
			client, scheme = verifiedSource(c, proxies)
		}
		host := string(c.Request.Header.Host())
		var ok bool
		var approved string
		if media {
			approved, ok = policy.Authorize(host, client, scheme == ipaccess.SchemeHTTPS, now)
		} else {
			ok = policy.AuthorizeOpen(host, client, scheme, now)
		}
		if !ok {
			c.Header("Cache-Control", "no-store")
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		if media && approved != "" {
			c.Set(approvedHostKey, approved)
		}
		c.Next(ctx)
	}
}

// verifiedSource 直连只认 TCP 对端。仅可信末跳可覆盖客户地址和协议，缺失或多值均拒绝。
func verifiedSource(c *app.RequestContext, proxies []netip.Prefix) (netip.Addr, ipaccess.Scheme) {
	peer, ok := c.RemoteAddr().(*net.TCPAddr)
	if !ok || peer == nil {
		return netip.Addr{}, ipaccess.SchemeUnknown
	}
	addr := peer.AddrPort().Addr().Unmap()
	for _, p := range proxies {
		if !p.Contains(addr) {
			continue
		}
		real := c.Request.Header.PeekAll("X-Real-IP")
		if len(real) != 1 {
			return netip.Addr{}, ipaccess.SchemeUnknown
		}
		client, err := netip.ParseAddr(strings.TrimSpace(string(real[0])))
		if err != nil || client.Zone() != "" || client.Unmap().IsUnspecified() || client.Unmap().IsMulticast() {
			return netip.Addr{}, ipaccess.SchemeUnknown
		}
		return client.Unmap(), ipaccess.ForwardedScheme(c.Request.Header.PeekAll("X-Forwarded-Proto"))
	}
	if conn, tls := c.GetConn().(network.ConnTLSer); tls {
		if !conn.ConnectionState().HandshakeComplete {
			return netip.Addr{}, ipaccess.SchemeUnknown
		}
		return addr, ipaccess.SchemeHTTPS
	}
	return addr, ipaccess.SchemeHTTP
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
