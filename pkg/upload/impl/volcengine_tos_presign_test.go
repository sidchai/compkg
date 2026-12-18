package impl

import (
	"net/url"
	"strings"
	"testing"
)

func TestVolcObjectKeyFromURL(t *testing.T) {
	v := &VolcEngineTos{bucketName: "ca-audio", endpoint: "tos-cn-beijing.volces.com"}
	want := "audio/2026/12/08/录音记录.mp3"
	encoded := url.PathEscape("录音记录")
	cases := []string{
		"https://ca-audio.tos-cn-beijing.volces.com/audio/2026/12/08/" + encoded + ".mp3",
		"http://ca-audio.tos-cn-beijing.volces.com/audio/2026/12/08/" + encoded + ".mp3?X-Tos-Signature=abc",
		"voldtos://ca-audio/audio/2026/12/08/" + encoded + ".mp3",
		"audio/2026/12/08/" + encoded + ".mp3",
		want,
	}
	for _, in := range cases {
		got := v.objectKeyFromURL(in)
		if got != want {
			t.Errorf("objectKeyFromURL(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestVolcGetPresignedURL_NilClient(t *testing.T) {
	v := &VolcEngineTos{bucketName: "ca-audio", endpoint: "tos-cn-beijing.volces.com"}
	_, err := v.GetPresignedURL("https://ca-audio.tos-cn-beijing.volces.com/a.mp3")
	if err == nil || !strings.Contains(err.Error(), "tosClient is nil") {
		t.Fatalf("nil client err = %v", err)
	}
}

func TestVolcGetPresignedURL_EmptyKey(t *testing.T) {
	cli, err := NewClientV2("tos-cn-beijing.volces.com", "ak", "sk", "cn-beijing")
	if err != nil {
		t.Fatal(err)
	}
	v := &VolcEngineTos{
		tosClient:  cli,
		bucketName: "ca-audio",
		endpoint:   "tos-cn-beijing.volces.com",
	}
	_, err = v.GetPresignedURL("   ")
	if err == nil || !strings.Contains(err.Error(), "object key is empty") {
		t.Fatalf("empty key err = %v", err)
	}
}

func TestVolcGetPresignedURL_SignsGET(t *testing.T) {
	cli, err := NewClientV2("tos-cn-beijing.volces.com", "ak-test", "sk-test", "cn-beijing")
	if err != nil {
		t.Fatal(err)
	}
	v := &VolcEngineTos{
		tosClient:  cli,
		bucketName: "ca-audio",
		endpoint:   "tos-cn-beijing.volces.com",
		expires:    120,
	}
	signed, err := v.GetPresignedURL("https://ca-audio.tos-cn-beijing.volces.com/audio/2026/12/08/%E5%BD%95%E9%9F%B3.mp3?X-Tos-Signature=old")
	if err != nil {
		t.Fatal(err)
	}
	u, err := url.Parse(signed)
	if err != nil {
		t.Fatal(err)
	}
	if u.Host != "ca-audio.tos-cn-beijing.volces.com" {
		t.Fatalf("host = %s", u.Host)
	}
	if u.Query().Get("X-Tos-Expires") != "120" {
		t.Fatalf("expires = %s", u.Query().Get("X-Tos-Expires"))
	}
	if u.Query().Get("X-Tos-Signature") == "" {
		t.Fatal("missing signature")
	}
	if u.Query().Get("X-Tos-Algorithm") != "TOS4-HMAC-SHA256" {
		t.Fatalf("algorithm = %s", u.Query().Get("X-Tos-Algorithm"))
	}
	// 只编码一次：%E5 不能再变成 %25E5
	if strings.Contains(u.EscapedPath(), "%25") {
		t.Fatalf("key double encoded: %s", u.EscapedPath())
	}
	if !strings.Contains(u.EscapedPath(), "%E5%BD%95%E9%9F%B3.mp3") {
		t.Fatalf("path = %s", u.EscapedPath())
	}
}
