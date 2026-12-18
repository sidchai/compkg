package ipaccess

import (
	"testing"
	"time"
)

// 同一入口显式写 443 与默认端口等价，非标准端口不能串用。
func TestIPAccessPolicy(t *testing.T) {
	end := time.Date(2030, 1, 1, 0, 0, 0, 0, time.UTC)
	now := end.Add(-time.Second)
	p, err := New(true, []string{"192.0.2.1", "192.0.2.2:8443", "[2001:db8::1]:443", "[2001:db8::2]:8443"}, end.Format(time.RFC3339))
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ host, want string }{
		{"example.test", ""}, {"Gateway.example.test:8443", ""}, {"localhost", ""}, {"example.test.", ""},
		{"192.0.2.1", "192.0.2.1"}, {"192.0.2.1:443", "192.0.2.1"}, {"192.0.2.2:8443", "192.0.2.2:8443"},
		{"[2001:db8::1]", "[2001:db8::1]"}, {"[2001:db8:0::2]:8443", "[2001:db8::2]:8443"},
	} {
		got, ok := p.Authorize(tc.host, true, now)
		if !ok || got != tc.want {
			t.Errorf("解析 %s 得到 %q, %t", tc.host, got, ok)
		}
		if tc.want != "" {
			if _, ok := p.Authorize(tc.host, false, now); ok {
				t.Error("明文 IP 获准")
			}
			if _, ok := p.Authorize(tc.host, true, end); ok {
				t.Error("到期仍可访问")
			}
		}
	}
	for _, host := range []string{"", "192.0.2.2", "192.0.2.1:8443", "203.0.113.9", "192.0.2.1.", "127.1", "0x7f000001", "0177.0.0.1", "2130706433", "example.test:", "example.test:0", "example.test:65536", "[192.0.2.1]:443", "[::ffff:192.0.2.1]", "2001:db8::1", "[fe80::1%eth0]", "host,other", "x/path", "x@example.test", " a", "a..b", "-abc", "*.test"} {
		if _, ok := p.Authorize(host, true, now); ok {
			t.Errorf("不应放行 %q", host)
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
		{false, []string{"192.0.2.1"}, expiry}, {true, nil, expiry}, {true, []string{"192.0.2.1"}, ""},
	} {
		p, err := New(tc.on, tc.hosts, tc.until)
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := p.Authorize("192.0.2.1", true, now); ok {
			t.Fatal("授权条件不完整")
		}
		if _, ok := p.Authorize("portal.example", false, now); !ok {
			t.Fatal("域名必须继续走原有协议检查")
		}
	}
	for _, host := range []string{"0.0.0.0", "*", "[::]", "example.test", "192.0.2.1/24", "https://192.0.2.1", "192.0.2.1:0", "[2001:db8::1]:65536"} {
		if _, err := New(true, []string{host}, expiry); err == nil {
			t.Errorf("错误名单未被拒绝 %q", host)
		}
	}
	if _, err := New(true, []string{"192.0.2.1"}, "2030-01-01"); err == nil {
		t.Fatal("无时区截止时间")
	}
}
