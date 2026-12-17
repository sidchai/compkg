package recordcallback

import (
	"errors"
	"net/http"
	"strings"
	"time"
)

// Post 使用已经序列化的报文投递。上层只记录状态和耗时，避免通用请求日志输出地址、令牌或录音内容。
func Post(address, body string, headers map[string]string, timeout time.Duration) (*http.Response, error) {
	if body == "" {
		return nil, errors.New("回调报文为空")
	}
	req, err := http.NewRequest(http.MethodPost, address, strings.NewReader(body))
	if err != nil {
		return nil, errors.New("回调地址无效")
	}
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	client := http.Client{Timeout: timeout}
	resp, err := client.Do(req)
	if err != nil {
		return nil, errors.New("回调请求失败")
	}
	return resp, nil
}
