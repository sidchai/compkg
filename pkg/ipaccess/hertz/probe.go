package hertz

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"time"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/sidchai/compkg/pkg/ipaccess"
)

// externalProbe 专供公开固定状态路由，外部 HTTP 和 HTTPS 均按真实出口校验。
func externalProbe(policy ipaccess.Policy, proxies []netip.Prefix) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		client, scheme := verifiedSource(c, proxies)
		if !policy.AllowsProbe(string(c.Request.Header.Host()), client, scheme, time.Now()) {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		c.Next(ctx)
	}
}

// Probe 仅挂在探活路由。本机直连以外的请求交给本服务的入口判定。
func Probe(entry app.HandlerFunc) app.HandlerFunc {
	return func(ctx context.Context, c *app.RequestContext) {
		c.Header("Cache-Control", "no-store")
		var peer netip.Addr
		if addr, ok := c.RemoteAddr().(*net.TCPAddr); ok && addr != nil {
			peer = addr.AddrPort().Addr()
		}
		local, allowed := ipaccess.CheckLocalProbe(peer, &c.Request.Header)
		if !local {
			entry(ctx, c)
			return
		}
		if !allowed {
			c.AbortWithStatus(http.StatusForbidden)
			return
		}
		c.Next(ctx)
	}
}
