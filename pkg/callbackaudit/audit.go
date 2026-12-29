// Package callbackaudit 供首次推送、定时重试、手动重推及管理端查询共用。
package callbackaudit

import (
	"crypto/tls"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"syscall"
)

const (
	Pending   = "待推送"
	Sending   = "推送中"
	NoAddress = "未配置地址跳过"
	Limited   = "限流跳过"
	Blocked   = "出站拦截"
	Business  = "业务校验失败"
	MaxBytes  = 64 << 10
)

// Summary 存入已有 response_message，不保留原始响应。HTTP状态和业务结果分开。
type Summary struct {
	HTTPStatus  int    `json:"httpStatus,omitempty"`
	Code        string `json:"code,omitempty"`
	Status      string `json:"status,omitempty"`
	Message     string `json:"msg,omitempty"`
	Environment string `json:"environmentName,omitempty"`
}

type Decoder func(string, http.Header, string, string) (string, error)

func Target(raw string) string {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.Hostname() == "" || (u.Scheme != "http" && u.Scheme != "https") {
		return ""
	}
	u.RawQuery, u.Fragment, u.RawFragment, u.ForceQuery = "", "", "", false
	return u.String()
}

func Reason(err error) string {
	var dns *net.DNSError
	var timeout net.Error
	var verification *tls.CertificateVerificationError
	text := strings.ToLower(err.Error())
	switch {
	case errors.As(err, &dns) || strings.Contains(text, "解析"):
		return "DNS失败"
	case errors.As(err, &timeout) && timeout.Timeout():
		return "连接超时"
	case errors.As(err, &verification) || strings.Contains(text, "tls:") || strings.Contains(text, "x509:"):
		return "TLS错误"
	case errors.Is(err, syscall.ECONNREFUSED):
		return "连接拒绝"
	case strings.Contains(text, "不允许") || strings.Contains(text, "公网") || strings.Contains(text, "回调地址") || strings.Contains(text, "禁止"):
		return Blocked
	default:
		return "回调连接失败"
	}
}

var codePattern = regexp.MustCompile(`^[a-zA-Z0-9_.-]{1,24}$`)
var sensitive = regexp.MustCompile(`(?i)token|secret|signature|cookie|bearer|password|authorization|密码|密钥|凭证|https?://|[0-9]{7}|[a-zA-Z0-9_-]{24}|[=@<>{}\r\n]`)

func scalar(raw json.RawMessage) string {
	var s string
	if json.Unmarshal(raw, &s) != nil {
		s = string(raw)
	}
	if !codePattern.MatchString(s) || sensitive.MatchString(s) || s == "null" {
		return ""
	}
	return s
}

// Parse 同样用于历史行，禁止把旧版任意响应原样传给浏览器。
func Parse(raw string) Summary {
	var fields struct {
		Code, Status    json.RawMessage
		Msg             string
		HTTPStatus      int
		EnvironmentName string
	}
	if len(raw) > MaxBytes || json.Unmarshal([]byte(raw), &fields) != nil {
		return Summary{}
	}
	s := Summary{Code: scalar(fields.Code), Status: scalar(fields.Status)}
	if !sensitive.MatchString(fields.Msg) {
		r := []rune(fields.Msg)
		s.Message = string(r[:min(len(r), 100)])
	}
	if fields.HTTPStatus >= 100 && fields.HTTPStatus <= 599 {
		s.HTTPStatus = fields.HTTPStatus
	}
	if !sensitive.MatchString(fields.EnvironmentName) && len(fields.EnvironmentName) <= 200 {
		s.Environment = fields.EnvironmentName
	}
	return s
}

// Evaluate 不改变传输层的地址及重定向限制。callback_code=0 保留给未发送，负数表示失败。
func Evaluate(rsp *http.Response, sendErr error, account int64, target, nonce, environment string, decode Decoder) (code int, reason, body string) {
	s := Summary{Environment: environment}
	defer func() { b, _ := json.Marshal(s); body = string(b) }()
	if rsp != nil && rsp.Body != nil {
		defer rsp.Body.Close()
	}
	if sendErr != nil {
		return -1, Reason(sendErr), ""
	}
	if rsp == nil {
		return -1, "回调连接失败", ""
	}
	s.HTTPStatus = rsp.StatusCode
	code = rsp.StatusCode
	if code != 200 {
		reason = "HTTP非200"
	}
	if rsp.Body == nil {
		return -1, "回调响应无法读取", ""
	}
	raw, err := io.ReadAll(io.LimitReader(rsp.Body, MaxBytes+1))
	if err != nil || len(raw) > MaxBytes {
		if code != 200 {
			return code, reason, ""
		}
		return -1, "回调响应无法读取或超过限制", ""
	}
	plain, err := decode(target, rsp.Header, string(raw), nonce)
	if err != nil {
		if code != 200 {
			return code, reason, ""
		}
		return -1, "回调响应校验失败", ""
	}
	clean := Parse(plain)
	s.Code, s.Status, s.Message = clean.Code, clean.Status, clean.Message
	if code != 200 {
		return code, reason, ""
	}
	// 按企业独立配置，未约定业务码时保留 HTTP 200 口径。
	if cfg := os.Getenv("IOT_CALLBACK_SUCCESS_CODES"); cfg != "" {
		var rules map[string][]string
		if json.Unmarshal([]byte(cfg), &rules) != nil {
			return -2, "业务成功码配置无效", ""
		}
		if accepted, ok := rules[strconv.FormatInt(account, 10)]; ok && (s.Code == "" || !slices.Contains(accepted, s.Code)) {
			return -2, Business, ""
		}
	}
	return code, "", ""
}
