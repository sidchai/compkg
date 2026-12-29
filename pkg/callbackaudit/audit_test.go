package callbackaudit

import (
	"errors"
	"io"
	"net/http"
	"strings"
	"syscall"
	"testing"
)

func TestResult(t *testing.T) {
	t.Setenv("IOT_CALLBACK_SUCCESS_CODES", `{"7":["0"]}`)
	for _, tt := range []struct {
		status  int
		payload string
		want    int
	}{
		{200, `{"code":0,"msg":"ok","token":"secret"}`, 200},
		{200, `{"code":2,"msg":"token: secret"}`, -2},
		{200, `{}`, -2}, {429, `{"code":4,"msg":"限流"}`, 429},
		{200, strings.Repeat("a", MaxBytes+1), -1},
	} {
		rsp := &http.Response{StatusCode: tt.status, Body: io.NopCloser(strings.NewReader(tt.payload))}
		got, _, body := Evaluate(rsp, nil, 7, "", "", "测试", func(_ string, _ http.Header, s, _ string) (string, error) { return s, nil })
		if got != tt.want || strings.Contains(body, "secret") || Parse(body).HTTPStatus != tt.status {
			t.Fatal(got, body)
		}
	}
	if Target("https://example.org/hook?secret=1#x") != "https://example.org/hook" || Target("https://a:b@example.org") != "" {
		t.Fatal("target")
	}
	if Reason(syscall.ECONNREFUSED) != "连接拒绝" || Reason(errors.New("客户回调目标不是允许的公网地址")) != Blocked {
		t.Fatal("reason")
	}
}
