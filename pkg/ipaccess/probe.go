package ipaccess

import (
	"net/netip"
	"strings"
)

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
