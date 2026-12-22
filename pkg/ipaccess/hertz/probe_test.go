package hertz

import (
	"context"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/test/mock"
	"github.com/spf13/viper"
)

// TestProbeBoundary 验证探活只豁免本机直连，可信末跳即便在本机也必须校验外部请求。
func TestProbeBoundary(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	const local, target, client = "127.0.0.1", "192.0.2.40:8443", "203.0.113.8"
	viper.Set("security.allowIpAccess", true)
	viper.Set("security.allowedIpHosts", []string{client})
	viper.Set("security.trustedProxies", []string{local, "::1"})
	h := server.New()
	entries := MustOpenRoutes()
	ok := func(_ context.Context, c *app.RequestContext) { c.Status(204) }
	h.GET("/ping", entries.Probe, ok)
	h.GET("/business", entries.Customer, ok)
	for _, tc := range []struct {
		name, peer, host string
		tls              bool
		headers          []string
		want             int
	}{
		{"直连本机", local, "127.0.0.1:16100", false, nil, 204},
		{"本机 IPv6", "::1", "[::1]:16100", false, nil, 204},
		{"本机域名", local, "localhost:16100", false, nil, 204},
		{"远端声明本机", client, "127.0.0.1:16100", true, nil, 403},
		{"远端声明本机域名", client, "LOCALHOST.:16100", true, nil, 403},
		{"回环目标携带代理头", local, local, false, []string{"X-Real-IP", client, "X-Forwarded-Proto", "https"}, 403},
		{"回环目标携带转发链", local, local, false, []string{"Forwarded", "for=203.0.113.8"}, 403},
		{"回环目标携带代理来源", local, local, false, []string{"X-Forwarded-For", client}, 403},
		{"回环目标端口非法", local, "127.0.0.1:0", false, nil, 403},
		{"外部目标缺转发信息", local, target, false, nil, 403},
		{"同机代理已登记", local, target, false, []string{"X-Real-IP", client, "X-Forwarded-Proto", "https"}, 204},
		{"同机代理未登记", local, target, false, []string{"X-Real-IP", "203.0.113.9", "X-Forwarded-Proto", "https"}, 403},
		{"同机代理重复地址", local, target, false, []string{"X-Real-IP", client, "X-Real-IP", client, "X-Forwarded-Proto", "https"}, 403},
		{"同机转发 HTTP", local, target, false, []string{"X-Real-IP", client, "X-Forwarded-Proto", "http"}, 204},
		{"可信代理缺少协议", local, target, false, []string{"X-Real-IP", client}, 403},
		{"可信代理多协议", local, target, false, []string{"X-Real-IP", client, "X-Forwarded-Proto", "http", "X-Forwarded-Proto", "https"}, 403},
		{"可信代理未知协议", local, target, false, []string{"X-Real-IP", client, "X-Forwarded-Proto", "ftp"}, 403},
		{"已登记 HTTP 直连", client, target, false, nil, 204},
		{"名单外 HTTP 直连", "203.0.113.9", target, false, []string{"X-Real-IP", client, "X-Forwarded-Proto", "http"}, 403},
		{"公网直连 TLS", client, target, true, nil, 204},
		{"未登记直连 TLS", "203.0.113.9", target, true, []string{"X-Real-IP", client}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := h.Engine.NewContext()
			peer := testPeer{mock.NewConn(""), tc.peer}
			if tc.tls {
				c.SetConn(tlsPeer{peer})
			} else {
				c.SetConn(peer)
			}
			c.Request.SetRequestURI("/ping")
			c.Request.Header.SetMethod("GET")
			c.Request.Header.SetHost(tc.host)
			for i := 0; i < len(tc.headers); i += 2 {
				c.Request.Header.Add(tc.headers[i], tc.headers[i+1])
			}
			h.Engine.ServeHTTP(context.Background(), c)
			if c.Response.StatusCode() != tc.want || string(c.Response.Header.Peek("Cache-Control")) != "no-store" {
				t.Fatalf("探活 HTTP %d，预期 %d 且禁止缓存", c.Response.StatusCode(), tc.want)
			}
		})
	}
	// 业务路由不继承本机探活例外。已登记客户的 HTTP IP 业务进入原有处理，名单外仍拒绝。
	for _, tc := range []struct {
		peer, host string
		want       int
	}{
		{local, local, 403},
		{client, target, 204},
		{"203.0.113.9", target, 403},
	} {
		c := h.Engine.NewContext()
		c.SetConn(testPeer{mock.NewConn(""), tc.peer})
		c.Request.SetRequestURI("/business")
		c.Request.Header.SetMethod("GET")
		c.Request.Header.SetHost(tc.host)
		h.Engine.ServeHTTP(context.Background(), c)
		if c.Response.StatusCode() != tc.want {
			t.Fatalf("业务入口 %s -> %s HTTP %d，预期 %d", tc.peer, tc.host, c.Response.StatusCode(), tc.want)
		}
	}
}
