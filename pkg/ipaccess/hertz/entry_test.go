package hertz

import (
	"context"
	"crypto/tls"
	"net"
	"strings"
	"testing"

	"github.com/cloudwego/hertz/pkg/app"
	"github.com/cloudwego/hertz/pkg/app/server"
	"github.com/cloudwego/hertz/pkg/common/test/mock"
	"github.com/spf13/viper"
)

type testPeer struct {
	*mock.Conn
	address string
}

func (p testPeer) RemoteAddr() net.Addr { return &net.TCPAddr{IP: net.ParseIP(p.address), Port: 1234} }

type tlsPeer struct{ testPeer }

func (p tlsPeer) Handshake() error { return nil }
func (p tlsPeer) ConnectionState() tls.ConnectionState {
	return tls.ConnectionState{HandshakeComplete: true}
}

// TestIPAccessExpiryConfig 缺省截止时间可以启动，非空非法时间或错误类型不能变成长期授权。
func TestIPAccessExpiryConfig(t *testing.T) {
	for _, tc := range []struct {
		name    string
		value   any
		wantErr bool
	}{
		{"省略", nil, false},
		{"空串", "", false},
		{"北京时间", "2099-01-01 08:00:00", false},
		{"格式错误", "2099-01-01", true},
		{"数组", []string{"2099-01-01"}, true},
		{"对象", map[string]any{"year": 2099}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			viper.Reset()
			t.Cleanup(viper.Reset)
			viper.Set("security.allowIpAccess", true)
			viper.Set("security.allowedIpHosts", []string{"192.0.2.11"})
			if tc.value != nil {
				viper.Set("security.ipAccessExpiresAt", tc.value)
			}
			defer func() {
				failure := recover()
				msg, _ := failure.(error)
				reason, _ := failure.(string)
				if msg != nil {
					reason = msg.Error()
				}
				if (failure != nil) != tc.wantErr || (failure != nil && !strings.Contains(reason, "ipAccessExpiresAt")) {
					t.Fatalf("截止时间配置校验异常 %v", failure)
				}
			}()
			MustOpenMiddleware()
		})
	}
}

// TestIPAccessWildcardScalar 验证错误的标量配置不能经 Viper 隐式转换为全部开放。
func TestIPAccessWildcardScalar(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("security.allowIpAccess", true)
	viper.Set("security.allowedIpHosts", "*")
	defer func() {
		msg, _ := recover().(string)
		if !strings.Contains(msg, "allowedIpHosts") {
			t.Fatal("标量通配符未被拒绝")
		}
	}()
	MustOpenMiddleware()
}

// 同时覆盖直连 TLS、可信末跳以及缺失或多值的协议和来源。
func TestIPAccessVerifiedTransport(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("security.allowIpAccess", true)
	viper.Set("security.allowedIpHosts", []string{"198.51.100.88", "203.0.113.8"})
	viper.Set("security.allowedMediaIpHosts", []string{"192.0.2.11:9443"})
	viper.Set("security.ipAccessExpiresAt", "2099-01-01T00:00:00Z")
	viper.Set("security.trustedProxies", []string{"192.0.2.4/30"})
	h := server.New()
	h.POST("/client", MustMediaMiddleware(), func(ctx context.Context, c *app.RequestContext) {
		c.String(200, ApprovedHost(c))
	})
	for _, tc := range []struct {
		name         string
		trusted, tls bool
		real, proto  []string
		status       int
	}{
		{"direct TLS", false, true, nil, nil, 200},
		{"direct TLS ignores forwarded IP", false, true, []string{"203.0.113.99"}, []string{"https"}, 200},
		{"trusted unknown client", true, false, []string{"203.0.113.99"}, []string{"https"}, 403},
		{"client equals target", true, false, []string{"192.0.2.11"}, []string{"https"}, 403},
		{"untrusted", false, false, []string{"203.0.113.8"}, []string{"https"}, 403},
		{"trusted", true, false, []string{"203.0.113.8"}, []string{"https"}, 200},
		{"missing real IP", true, false, nil, []string{"https"}, 403},
		{"invalid real IP", true, false, []string{"bad"}, []string{"https"}, 403},
		{"multiple IPs", true, false, []string{"203.0.113.8", "203.0.113.9"}, []string{"https"}, 403},
		{"multiple protocols", true, false, []string{"203.0.113.8"}, []string{"https", "https"}, 403},
		{"TLS upstream only", true, true, []string{"203.0.113.8"}, []string{"http"}, 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := h.Engine.NewContext()
			peer := testPeer{mock.NewConn(""), "198.51.100.88"}
			if tc.trusted {
				peer.address = "192.0.2.5"
			}
			if tc.tls {
				c.SetConn(tlsPeer{peer})
			} else {
				c.SetConn(peer)
			}
			c.Request.SetRequestURI("/client")
			c.Request.Header.SetMethod("POST")
			c.Request.Header.SetHost("192.0.2.11:9443")
			c.Request.Header.Set("X-Forwarded-Host", "unrelated.example")
			c.Request.Header.Set("X-Forwarded-For", "203.0.113.8")
			for _, v := range tc.real {
				c.Request.Header.Add("X-Real-IP", v)
			}
			for _, v := range tc.proto {
				c.Request.Header.Add("X-Forwarded-Proto", v)
			}
			h.Engine.ServeHTTP(context.Background(), c)
			if c.Response.StatusCode() != tc.status {
				t.Fatalf("HTTP %d", c.Response.StatusCode())
			}
			if tc.status == 200 && string(c.Response.Body()) != "192.0.2.11:9443" {
				t.Fatal("未保留已验证入口")
			}
			if tc.status == 403 && string(c.Response.Header.Peek("Cache-Control")) != "no-store" {
				t.Fatal("拒绝响应不应缓存")
			}
		})
	}
	for _, value := range []string{"*", "0.0.0.0/0", "::/0", "0.0.0.0", "proxy.example.test"} {
		if _, err := parseProxies([]string{value}); err == nil {
			t.Errorf("不能信任 %s", value)
		}
	}
}

// TestOpenVerifiedTransport 开放入口同时接受可信末跳转发的 HTTP 和 HTTPS，缺失或多值协议仍拒绝。
func TestOpenVerifiedTransport(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("security.allowIpAccess", true)
	viper.Set("security.allowedIpHosts", []string{"203.0.113.8"})
	viper.Set("security.ipAccessExpiresAt", "2099-01-01T00:00:00Z")
	viper.Set("security.trustedProxies", []string{"192.0.2.5"})
	h := server.New()
	h.POST("/client", MustOpenMiddleware(), func(ctx context.Context, c *app.RequestContext) {
		c.Status(204)
	})
	for _, tc := range []struct {
		name, proto string
		status      int
	}{
		{"https", "https", 204},
		{"http", "http", 204},
		{"missing", "", 403},
		{"unknown", "ftp", 403},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := h.Engine.NewContext()
			c.SetConn(testPeer{mock.NewConn(""), "192.0.2.5"})
			c.Request.SetRequestURI("/client")
			c.Request.Header.SetMethod("POST")
			c.Request.Header.SetHost("192.0.2.11:8443")
			c.Request.Header.Set("X-Real-IP", "203.0.113.8")
			if tc.proto != "" {
				c.Request.Header.Set("X-Forwarded-Proto", tc.proto)
			}
			h.Engine.ServeHTTP(context.Background(), c)
			if c.Response.StatusCode() != tc.status {
				t.Fatalf("HTTP %d，预期 %d", c.Response.StatusCode(), tc.status)
			}
		})
	}
}

// TestIPAccessDirectPeer 未获准的直连 TLS 客户不能凭转发头获得其他客户的授权。
func TestIPAccessDirectPeer(t *testing.T) {
	viper.Reset()
	t.Cleanup(viper.Reset)
	viper.Set("security.allowIpAccess", true)
	viper.Set("security.allowedIpHosts", []string{"203.0.113.8"})
	h := server.New()
	h.GET("/client", MustOpenMiddleware(), func(ctx context.Context, c *app.RequestContext) {
		if ApprovedHost(c) != "" {
			t.Error("普通入口不应设置媒体目标")
		}
		c.Status(204)
	})
	for _, tc := range []struct {
		peer   string
		status int
	}{
		{"203.0.113.8", 204}, {"198.51.100.77", 403},
	} {
		c := h.Engine.NewContext()
		c.SetConn(tlsPeer{testPeer{mock.NewConn(""), tc.peer}})
		c.Request.SetRequestURI("/client")
		c.Request.Header.SetMethod("GET")
		c.Request.Header.SetHost("192.0.2.11")
		c.Request.Header.Set("X-Real-IP", "203.0.113.8")
		c.Request.Header.Set("X-Forwarded-Proto", "https")
		h.Engine.ServeHTTP(context.Background(), c)
		if c.Response.StatusCode() != tc.status {
			t.Errorf("直连客户 %s HTTP %d", tc.peer, c.Response.StatusCode())
		}
	}
	// 开放入口同时接受直连 HTTP。未登记客户和伪造转发头仍按 TCP 对端拒绝。
	for _, tc := range []struct {
		peer   string
		status int
	}{
		{"203.0.113.8", 204}, {"198.51.100.77", 403},
	} {
		c := h.Engine.NewContext()
		c.SetConn(testPeer{mock.NewConn(""), tc.peer})
		c.Request.SetRequestURI("/client")
		c.Request.Header.SetMethod("GET")
		c.Request.Header.SetHost("192.0.2.11")
		c.Request.Header.Set("X-Real-IP", "203.0.113.8")
		c.Request.Header.Set("X-Forwarded-Proto", "http")
		h.Engine.ServeHTTP(context.Background(), c)
		if c.Response.StatusCode() != tc.status {
			t.Errorf("直连 HTTP 客户 %s HTTP %d", tc.peer, c.Response.StatusCode())
		}
	}
}
