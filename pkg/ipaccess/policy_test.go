package ipaccess

import (
	"net/netip"
	"strings"
	"testing"
	"time"
)

var testClient = netip.MustParseAddr("198.51.100.24")

// TestProbeTransport 覆盖 HTTP 和 HTTPS 的默认端口、名单边界、到期点与无效协议。
func TestProbeTransport(t *testing.T) {
	until := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	before := until.Add(-time.Nanosecond)
	p, err := NewMedia(true, []string{"*"}, []string{"192.0.2.10:80", "192.0.2.11", "[2001:db8::1]:8080"}, until.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host   string
		scheme Scheme
		want   bool
	}{
		{"192.0.2.10", SchemeHTTP, true},
		{"192.0.2.10:80", SchemeHTTP, true},
		{"192.0.2.10", SchemeHTTPS, false},
		{"192.0.2.11", SchemeHTTPS, true},
		{"192.0.2.11", SchemeHTTP, false},
		{"192.0.2.11:0", SchemeHTTP, false},
		{"192.0.2.11", SchemeUnknown, false},
		{"[2001:db8::1]:8080", SchemeHTTP, true},
	} {
		if got := p.AllowsProbe(tc.host, testClient, tc.scheme, before); got != tc.want {
			t.Errorf("目标 %s 协议 %d，探活放行 %t", tc.host, tc.scheme, got)
		}
		if p.AllowsProbe(tc.host, testClient, tc.scheme, until) || p.AllowsProbe(tc.host, netip.Addr{}, tc.scheme, before) {
			t.Error("到期或来源未知的 IP 探活不能放行")
		}
	}
	if !p.AllowsProbe("media.example.test", netip.Addr{}, SchemeUnknown, until) {
		t.Error("域名探活不受 IP 开关影响")
	}
}

// TestOpenIPTransport 开放入口同时放行已核实的 HTTP 和 HTTPS，名单、到期和未知协议仍拒绝。
func TestOpenIPTransport(t *testing.T) {
	until := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	before := until.Add(-time.Nanosecond)
	p, err := New(true, []string{testClient.String()}, until.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host   string
		client netip.Addr
		scheme Scheme
		now    time.Time
		want   bool
	}{
		{"192.0.2.1:8443", testClient, SchemeHTTPS, before, true},
		{"192.0.2.1:8443", testClient, SchemeHTTP, before, true},
		{"192.0.2.1", testClient, SchemeHTTP, before, true},
		{"192.0.2.1", testClient, SchemeHTTPS, before, true},
		{"192.0.2.1:8443", netip.MustParseAddr("203.0.113.11"), SchemeHTTP, before, false},
		{"192.0.2.1:8443", testClient, SchemeUnknown, before, false},
		{"192.0.2.1:8443", testClient, SchemeHTTP, until, false},
		{"192.0.2.1:8443", netip.Addr{}, SchemeHTTP, before, false},
		{"portal.example.test", netip.Addr{}, SchemeUnknown, until, true},
		{"portal.example.test", testClient, SchemeHTTP, before, true},
	} {
		if got := p.AuthorizeOpen(tc.host, tc.client, tc.scheme, tc.now); got != tc.want {
			t.Errorf("目标 %s 协议 %d 放行=%t，预期 %t", tc.host, tc.scheme, got, tc.want)
		}
	}
	if _, ok := p.Authorize("192.0.2.1:8443", testClient, false, before); ok {
		t.Error("管理和媒体入口仍拒绝明文 IP")
	}
	closed, err := New(false, []string{testClient.String()}, "")
	if err != nil || closed.AuthorizeOpen("192.0.2.1", testClient, SchemeHTTP, before) {
		t.Fatal("关闭开关后开放 HTTP IP 不能放行")
	}
}

// TestClientIPAccess 同一目标只放行名单内客户，切换域名后不附加出口校验。
func TestClientIPAccess(t *testing.T) {
	p, err := New(true, []string{testClient.String(), "2001:db8::7"}, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		host, client string
		https, allow bool
	}{
		{"192.0.2.1:8443", testClient.String(), true, true},
		{"192.0.2.1", "2001:db8::7", true, true},
		{"[2001:db8::8]", "::ffff:198.51.100.24", true, true},
		{"192.0.2.1:8443", "203.0.113.11", true, false},
		{"198.51.100.24", "203.0.113.11", true, false},
		{"192.0.2.1", testClient.String(), false, false},
		{"portal.example.test", "203.0.113.11", true, true},
		{"192.0.2.1", "", true, false},
	} {
		source, _ := netip.ParseAddr(tc.client)
		if _, ok := p.Authorize(tc.host, source, tc.https, time.Now()); ok != tc.allow {
			t.Errorf("目标 %q 来源 %q 放行=%t", tc.host, tc.client, ok)
		}
	}
	for _, bad := range []string{"", "*", "192.0.2.40:8443", "203.0.113.0/24", "0.0.0.0", "::", "224.0.0.1", "ff02::1", "fe80::1%en0", "a.example.test"} {
		if _, err := New(true, []string{testClient.String(), bad}, ""); err == nil || !strings.Contains(err.Error(), "allowedIpHosts") {
			t.Errorf("非法客户出口未被拒绝 %q", bad)
		}
	}
}

// TestIPAccessAllClients 所有出口都要提供有效来源，且仍受 HTTPS、开关和截止时刻约束。
func TestIPAccessAllClients(t *testing.T) {
	const host = "192.0.2.40:8443"
	end := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	before := end.Add(-time.Second)
	p, err := New(true, []string{"*"}, "2030-01-01 08:00:00")
	if err != nil || p.ClientScope() != "全部" || !p.HasExpiry() || !p.Active(before) || p.Active(end) {
		t.Fatalf("所有出口及截止时刻校验异常 %v", err)
	}
	for _, ip := range []string{"203.0.113.1", "198.51.100.23", "2001:db8::5", "::ffff:192.0.2.1"} {
		client := netip.MustParseAddr(ip)
		if _, ok := p.Authorize(host, client, true, before); !ok {
			t.Errorf("有效来源 %s 在截止前被拒绝", ip)
		}
		if _, ok := p.Authorize(host, client, false, before); ok {
			t.Error("不应放行明文 IP 请求")
		}
		if _, ok := p.Authorize(host, client, true, end); ok {
			t.Error("截止时刻仍可通过 IP 访问")
		}
	}
	for _, ip := range []string{"", "0.0.0.0", "::", "::ffff:0.0.0.0", "ff02::1", "224.0.0.1", "fe80::1%en0"} {
		client, _ := netip.ParseAddr(ip)
		if _, ok := p.Authorize(host, client, true, before); ok {
			t.Errorf("无效来源 %q 被放行", ip)
		}
	}
	if _, ok := p.Authorize("portal.example.test", netip.Addr{}, false, end); !ok {
		t.Error("域名不应受出口策略影响")
	}
	closed, err := New(false, []string{"*"}, "")
	if err != nil || closed.Active(before) {
		t.Fatal("关闭开关时通配符不应生效")
	}
	for _, clients := range [][]string{{"*", "*"}, {"*", "203.0.113.8"}, {"203.0.113.8", "*"}, {"0.0.0.0/0"}, {"::/0"}} {
		if _, err := New(true, clients, ""); err == nil {
			t.Errorf("接受了无效的来源列表 %v", clients)
		}
	}
	if _, err := New(true, []string{"*"}, "bad-time"); err == nil {
		t.Error("截止时间错误不能变成长期开放")
	}
}

// TestIPAccessAllClientsMedia 所有出口模式下，链接仍只可使用已登记的媒体地址。
func TestIPAccessAllClientsMedia(t *testing.T) {
	now := time.Now()
	p, err := NewMedia(true, []string{"*"}, []string{"192.0.2.40:8443"}, "")
	if err != nil || !p.Active(now) || p.HasExpiry() {
		t.Fatalf("媒体长期授权配置异常 %v", err)
	}
	if got, ok := p.Authorize("192.0.2.40:8443", testClient, true, now); !ok || got != "192.0.2.40:8443" {
		t.Fatalf("获批目标未正确返回 %q", got)
	}
	for _, host := range []string{"192.0.2.40", "192.0.2.41:8443", "192.0.2.40:0", testClient.String()} {
		if _, ok := p.Authorize(host, testClient, true, now); ok {
			t.Errorf("媒体放行了未获批目标 %q", host)
		}
	}
	if empty, err := NewMedia(true, []string{"*"}, nil, ""); err != nil || empty.Active(now) {
		t.Error("媒体目标为空时不得启用 IP 入口")
	}
	if _, err := NewMedia(true, []string{"*"}, []string{"*"}, ""); err == nil {
		t.Error("媒体目标不能使用通配符")
	}
}

// TestIPAccessPolicy 媒体同时验证来源和目标。显式 443 与默认端口等价，非标准端口不能串用。
func TestIPAccessPolicy(t *testing.T) {
	end := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	now := end.Add(-time.Second)
	p, err := NewMedia(true, []string{testClient.String()}, []string{"192.0.2.1", "192.0.2.2:8443", "[2001:db8::1]:443", "[2001:db8::2]:8443"}, end.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ host, want string }{
		{"example.test", ""}, {"Gateway.example.test:8443", ""}, {"localhost", ""}, {"example.test.", ""},
		{"192.0.2.1", "192.0.2.1"}, {"192.0.2.1:443", "192.0.2.1"}, {"192.0.2.2:8443", "192.0.2.2:8443"},
		{"[2001:db8::1]", "[2001:db8::1]"}, {"[2001:db8:0::2]:8443", "[2001:db8::2]:8443"},
	} {
		got, ok := p.Authorize(tc.host, testClient, true, now)
		if !ok || got != tc.want {
			t.Errorf("解析 %s 得到 %q, %t", tc.host, got, ok)
		}
		if tc.want != "" {
			if _, ok := p.Authorize(tc.host, testClient, false, now); ok {
				t.Error("明文 IP 获准")
			}
			if _, ok := p.Authorize(tc.host, testClient, true, end); ok {
				t.Error("到期仍可访问")
			}
		}
	}
	for _, host := range []string{"", "192.0.2.2", "192.0.2.1:8443", "203.0.113.9", "192.0.2.1.", "127.1", "0x7f000001", "0177.0.0.1", "2130706433", "example.test:", "example.test:0", "example.test:65536", "[192.0.2.1]:443", "[::ffff:192.0.2.1]", "2001:db8::1", "[fe80::1%eth0]", "host,other", "x/path", "x@example.test", " a", "a..b", "-abc", "*.test"} {
		if _, ok := p.Authorize(host, testClient, true, now); ok {
			t.Errorf("不应放行 %q", host)
		}
	}
}

// TestIPAccessExpiryFormats 用 UTC 表示同一截止时刻，覆盖跨日、显式时区及到期边界。
func TestIPAccessExpiryFormats(t *testing.T) {
	const host = "192.0.2.1"
	end := time.Date(2026, 12, 31, 16, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		value string
		want  time.Time
	}{
		{"2027-01-01 00:00:00", end},
		{"  2027-01-01 00:00:00  ", end},
		{"2027-01-01T00:00:00+08:00", end},
		{"2026-12-31T16:00:00Z", end},
		{"2026-12-31T11:00:00-05:00", end},
		{"2026-12-31T16:00:00.125Z", end.Add(125 * time.Millisecond)},
		{"2028-02-29 18:09:05", time.Date(2028, 2, 29, 10, 9, 5, 0, time.UTC)},
		{"0001-01-01T00:00:00Z", time.Time{}},
	} {
		t.Run(tc.value, func(t *testing.T) {
			p, err := New(true, []string{testClient.String()}, tc.value)
			if err != nil {
				t.Fatal(err)
			}
			if !p.HasExpiry() || !p.until.Equal(tc.want) {
				t.Fatalf("截止时刻 %v，预期 %v", p.until, tc.want)
			}
			for _, delta := range []time.Duration{-time.Nanosecond, 0, time.Nanosecond} {
				now := tc.want.Add(delta)
				if _, ok := p.Authorize(host, testClient, true, now); ok != (delta < 0) {
					t.Errorf("距截止时刻 %v，IP 放行=%t", delta, ok)
				}
				if _, ok := p.Authorize("portal.example", testClient, true, now); !ok {
					t.Error("截止时间不应影响域名入口")
				}
			}
		})
	}
}

// TestIPAccessNoExpiry 留空时仅取消到期限制，名单、端口和 HTTPS 要求仍生效。
func TestIPAccessNoExpiry(t *testing.T) {
	const host = "192.0.2.1:9443"
	future := time.Date(9999, 12, 31, 23, 59, 59, 0, time.UTC)
	for _, value := range []string{"", "   "} {
		p, err := NewMedia(true, []string{testClient.String()}, []string{host}, value)
		if err != nil || p.HasExpiry() || !p.Active(future) {
			t.Fatalf("空截止时间应长期有效，err=%v", err)
		}
		if got, ok := p.Authorize(host, testClient, true, future); !ok || got != host {
			t.Fatal("长期有效的已登记 HTTPS 入口被拒绝")
		}
		if _, ok := p.Authorize(host, testClient, false, future); ok {
			t.Fatal("长期有效不能放行明文请求")
		}
		for _, target := range []string{"192.0.2.1", "192.0.2.2:9443"} {
			if _, ok := p.Authorize(target, testClient, true, future); ok {
				t.Fatalf("未登记目标 %s 被放行", target)
			}
		}
	}
	if _, err := NewMedia(true, []string{testClient.String()}, []string{host, "*"}, ""); err == nil {
		t.Fatal("留空截止时间仍须校验完整名单")
	}
}

// TestIPAccessInvalidExpiry 非空的错误格式必须报错，不能退化为长期有效。
func TestIPAccessInvalidExpiry(t *testing.T) {
	for _, value := range []string{
		"2030-01-01", "2030-01-01 08:00", "2030-01-01 8:00:00", "2030-01-01 08:00:00.9",
		"2030-01-01T08:00:00", "2030-01-01 08:00:00+08:00", "2030-02-29 00:00:00", "2030-01-01 24:00:00",
	} {
		p, err := New(true, []string{"192.0.2.1"}, value)
		if err == nil || !strings.Contains(err.Error(), "YYYY-MM-DD HH:mm:ss") || !strings.Contains(err.Error(), "RFC3339") {
			t.Errorf("错误格式 %q 应提示两种可用写法", value)
		}
		if p.Active(time.Time{}) {
			t.Error("配置异常时不应放行 IP")
		}
	}
}

func TestIPAccessFailClosed(t *testing.T) {
	const expiry = "2030-01-01T08:00:00+08:00"
	now := time.Date(2029, 12, 31, 23, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		on    bool
		hosts []string
		until string
	}{
		{false, []string{"192.0.2.1"}, expiry}, {true, nil, expiry},
		{false, []string{"192.0.2.1"}, "invalid"}, {true, nil, "invalid"},
		{false, []string{"192.0.2.1"}, ""}, {true, nil, ""},
	} {
		p, err := New(tc.on, tc.hosts, tc.until)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := p.Authorize("192.0.2.1", testClient, true, now); ok {
			t.Fatal("授权条件不完整")
		}
		if _, ok := p.Authorize("portal.example", testClient, false, now); !ok {
			t.Fatal("域名必须继续走原有协议检查")
		}
	}
	media, err := NewMedia(true, []string{testClient.String()}, nil, "")
	if err != nil || media.Active(now) {
		t.Fatal("空媒体地址名单不能生效")
	}
	if _, ok := media.Authorize("192.0.2.1", testClient, true, now); ok {
		t.Fatal("空媒体地址名单放行 IP")
	}
	if _, ok := media.Authorize("media.example.test", testClient, true, now); !ok {
		t.Fatal("空媒体地址名单影响域名")
	}
	for _, host := range []string{"0.0.0.0", "*", "[::]", "example.test", "192.0.2.1/24", "https://192.0.2.1", "192.0.2.1:0", "[2001:db8::1]:65536"} {
		if _, err := NewMedia(true, []string{testClient.String()}, []string{host}, expiry); err == nil {
			t.Errorf("错误名单未被拒绝 %q", host)
		}
	}
}
