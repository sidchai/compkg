package ipaccess

import (
	"net/netip"
	"strings"
	"time"
)

// Scheme 区分已核实的 HTTP、HTTPS 和无法确认的原始协议。零值不允许 IP 探活。
type Scheme uint8

const (
	SchemeUnknown Scheme = iota
	SchemeHTTP
	SchemeHTTPS
)

// ForwardedScheme 只供可信末跳使用。缺失、多值及其他协议不能归为 HTTP。
func ForwardedScheme(values [][]byte) Scheme {
	if len(values) == 1 {
		switch strings.ToLower(strings.TrimSpace(string(values[0]))) {
		case "http":
			return SchemeHTTP
		case "https":
			return SchemeHTTPS
		}
	}
	return SchemeUnknown
}

// AllowsProbe 仅用于返回固定状态的公开探活。两种协议都执行出口校验。开放业务入口另由 AuthorizeOpen 判定。
func (p Policy) AllowsProbe(host string, client netip.Addr, scheme Scheme, now time.Time) bool {
	if scheme != SchemeHTTP {
		_, ok := p.Authorize(host, client, scheme == SchemeHTTPS, now)
		return ok
	}
	target, valid := parseAuthorityPort(host, 80)
	if !valid || !target.IsValid() {
		return valid // 有效域名沿用原探活流程。
	}
	_, ok := p.authorizeIP(target, client, now)
	return ok
}

// ProbeHeader 只读取探活的原始 Host 和转发标记，供 Fiber 和 Hertz 共用。
type ProbeHeader interface {
	Host() []byte
	PeekAll(string) [][]byte
}

// CheckLocalProbe 仅判定本机探活。非本机目标仍须走原有域名和客户 IP 入口策略。
// 这里必须传 TCP 对端，不能使用代理解析后的客户地址。
func CheckLocalProbe(peer netip.Addr, header ProbeHeader) (localTarget, allowed bool) {
	authority := string(header.Host())
	target, valid := parseAuthority(authority)
	name, _, _ := strings.Cut(authority, ":")
	isLocalhost := strings.EqualFold(strings.TrimSuffix(name, "."), "localhost")
	if !valid || (!target.Addr().IsLoopback() && !isLocalhost) {
		return false, false
	}
	if !peer.Unmap().IsLoopback() {
		return true, false
	}
	// 同机网关的 TCP 对端也可能是回环地址。转发请求不能借本机 Host 获得豁免。
	for _, key := range []string{"X-Real-IP", "X-Forwarded-Proto", "X-Forwarded-For", "X-Forwarded-Host", "X-Forwarded-Port", "Forwarded"} {
		if len(header.PeekAll(key)) != 0 {
			return true, false
		}
	}
	return true, true
}
