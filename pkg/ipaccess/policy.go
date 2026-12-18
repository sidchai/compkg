// Package ipaccess 控制客户使用的目标地址。来源可信性和业务权限由调用方独立校验。
package ipaccess

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"strconv"
	"strings"
	"time"
)

// Policy 为启动时编译的只读策略。零值允许域名，拒绝所有 IP 入口。
type Policy struct {
	hosts map[netip.AddrPort]string
	until *time.Time // nil 表示不设截止时间，显式配置的零时刻仍按已到期处理。
}

// New 先核对开关和目标名单，再选择是否限制有效期。即使长期有效，也必须校验每个 IP 和端口。
func New(enabled bool, hosts []string, expiresAt string) (Policy, error) {
	if !enabled || len(hosts) == 0 {
		return Policy{}, nil
	}
	p := Policy{hosts: make(map[netip.AddrPort]string, len(hosts))}
	if value := strings.TrimSpace(expiresAt); value != "" {
		until, err := parseExpiresAt(value)
		if err != nil {
			return Policy{}, err
		}
		p.until = &until
	}
	for i, host := range hosts {
		target, valid := parseAuthority(strings.TrimSpace(host))
		if !valid || !target.IsValid() {
			return Policy{}, fmt.Errorf("security.allowedIpHosts 第 %d 项须为目标 IP 或 IP:端口，IPv6 使用方括号", i+1)
		}
		// 媒体链接只使用配置生成的标准地址，不能回显请求中的原始 Host。
		canonical := target.String()
		if target.Port() == 443 {
			canonical = strings.TrimSuffix(canonical, ":443")
		}
		p.hosts[target] = canonical
	}
	return p, nil
}

// parseExpiresAt 保留 RFC3339 指定的时区。无时区的标准日期时间固定按北京时间解析，
// 避免容器时区或系统时区数据库差异改变实际截止时刻。
func parseExpiresAt(value string) (time.Time, error) {
	if until, err := time.Parse(time.RFC3339, value); err == nil {
		return until, nil
	}
	beijing := time.FixedZone("UTC+08:00", 8*60*60)
	until, err := time.ParseInLocation(time.DateTime, value, beijing)
	// Go 解析时允许小数秒和部分非定长写法，回显比对确保新格式严格精确到秒。
	if err != nil || until.Format(time.DateTime) != value {
		return time.Time{}, errors.New("security.ipAccessExpiresAt 须使用北京时间 YYYY-MM-DD HH:mm:ss 或带时区的 RFC3339 时间")
	}
	return until, nil
}

// HasExpiry 供启动日志区分已设置期限和长期有效，开关及名单状态仍由 Active 判断。
func (p Policy) HasExpiry() bool {
	return p.until != nil
}

// Active 没有获批入口时始终拒绝。设置期限后每次请求核对时间，截止时刻起拒绝新请求。
func (p Policy) Active(now time.Time) bool {
	return len(p.hosts) > 0 && (p.until == nil || now.Before(*p.until))
}

// Authorize 返回获批的 IP 地址和入口判定。域名返回空地址，继续使用原有域名与鉴权策略。
// https 必须来自实际 TLS 连接或可信末跳，不能直接使用请求头推断。
func (p Policy) Authorize(host string, https bool, now time.Time) (string, bool) {
	target, valid := parseAuthority(host)
	if !valid {
		return "", false
	}
	if !target.IsValid() {
		return "", true
	}
	if !https || !p.Active(now) {
		return "", false
	}
	authority, ok := p.hosts[target]
	return authority, ok
}

// parseAuthority 按 HTTP Host 语法拆分端口。域名用零值表示，错误格式不可回退为域名。
func parseAuthority(authority string) (netip.AddrPort, bool) {
	var zero netip.AddrPort
	host, port := authority, uint16(443)
	bracketed := strings.HasPrefix(host, "[")
	if bracketed && strings.HasSuffix(host, "]") {
		host = host[1 : len(host)-1]
	} else if strings.Contains(host, ":") {
		name, service, err := net.SplitHostPort(authority)
		if err != nil {
			return zero, false
		}
		value, err := strconv.ParseUint(service, 10, 16)
		if err != nil || value == 0 || service[0] == '0' {
			return zero, false
		}
		host, port = name, uint16(value)
	}
	if addr, err := netip.ParseAddr(host); err == nil {
		if addr.Is6() != bracketed || addr.Zone() != "" || addr.Is4In6() || addr.IsUnspecified() || addr.IsMulticast() {
			return zero, false
		}
		return netip.AddrPortFrom(addr, port), true
	}
	return zero, !bracketed && validDomain(host)
}

// validDomain 仅接受 DNS 主机名，拒绝带空白、路径、非标准数字地址和尾点 IP 的输入。
func validDomain(host string) bool {
	host = strings.TrimSuffix(host, ".")
	if host == "" || len(host) > 253 {
		return false
	}
	for label := range strings.SplitSeq(host, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for i := 0; i < len(label); i++ {
			c := label[i]
			if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '-') {
				return false
			}
		}
	}
	// 最后一段是十进制或十六进制数时，浏览器可能按 IPv4 解析。
	last := host[strings.LastIndexByte(host, '.')+1:]
	if strings.HasPrefix(last, "0x") || strings.HasPrefix(last, "0X") {
		return strings.Trim(last[2:], "0123456789abcdefABCDEF") != ""
	}
	return strings.Trim(last, "0123456789") != ""
}
