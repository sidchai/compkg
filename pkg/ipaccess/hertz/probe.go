package hertz

import (
	"context"
	"net"
	"net/http"
	"net/netip"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/sidchai/compkg/pkg/ipaccess"
)

// Probe 仅挂在探活路由。外部请求复用同一实例的客户入口，媒体端继续核对目标地址。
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
