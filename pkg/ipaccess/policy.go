// Package ipaccess 仅在通过 IP 访问时检查客户出口地址。目标站点由网关限定，媒体还须核对链接基址。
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
	clients    map[netip.Addr]struct{}
	mediaHosts map[netip.AddrPort]string // 仅媒体服务设置，空名单不允许 IP 播放或下载。
	until      *time.Time                // nil 表示不设截止时间，显式配置的零时刻仍按已到期处理。
}

// New 按客户出口 IP 精确匹配，不把端口、网段、目标 Host 或代理本身当作客户授权。
func New(enabled bool, clients []string, expiresAt string) (Policy, error) {
	if !enabled || len(clients) == 0 {
		return Policy{}, nil
	}
	p := Policy{clients: make(map[netip.Addr]struct{}, len(clients))}
	for i, raw := range clients {
		addr, err := netip.ParseAddr(strings.TrimSpace(raw))
		if err != nil || addr.Zone() != "" || addr.Unmap().IsUnspecified() || addr.Unmap().IsMulticast() {
			return Policy{}, fmt.Errorf("security.allowedIpHosts 第 %d 项须为单个客户出口 IP，不带端口或网段", i+1)
		}
		p.clients[addr.Unmap()] = struct{}{}
	}
	if value := strings.TrimSpace(expiresAt); value != "" {
		until, err := parseExpiresAt(value)
		if err != nil {
			return Policy{}, err
		}
		p.until = &until
	}
	return p, nil
}

// NewMedia 在客户来源策略上叠加独立的媒体目标校验，避免将任意请求地址写进播放链接。
func NewMedia(enabled bool, clients, hosts []string, expiresAt string) (Policy, error) {
	p, err := New(enabled, clients, expiresAt)
	if err != nil || !enabled {
		return p, err
	}
	p.mediaHosts = make(map[netip.AddrPort]string, len(hosts))
	for i, host := range hosts {
		target, valid := parseAuthority(strings.TrimSpace(host))
		if !valid || !target.IsValid() {
			return Policy{}, fmt.Errorf("security.allowedMediaIpHosts 第 %d 项须为目标 IP 或 IP:端口，IPv6 使用方括号", i+1)
		}
		// 媒体链接只使用配置生成的标准地址，不能回显请求中的原始 Host。
		canonical := target.String()
		if target.Port() == 443 {
			canonical = strings.TrimSuffix(canonical, ":443")
		}
		p.mediaHosts[target] = canonical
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
	return len(p.clients) > 0 && (p.mediaHosts == nil || len(p.mediaHosts) > 0) &&
		(p.until == nil || now.Before(*p.until))
}

// Authorize 用 Host 区分域名和 IP 入口，名单只匹配已核实的客户地址。域名继续原有鉴权。
// client 和 https 必须来自同一条直连 TLS 连接或可信末跳，不能直接取自客户声明的头。
func (p Policy) Authorize(host string, client netip.Addr, https bool, now time.Time) (string, bool) {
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
	if _, allowed := p.clients[client.Unmap()]; !allowed {
		return "", false
	}
	if p.mediaHosts != nil {
		authority, ok := p.mediaHosts[target]
		return authority, ok
	}
	// 非媒体入口由网关校验目标。返回非空地址仅用于区分已通过的 IP 请求与域名请求。
	return target.String(), true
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
