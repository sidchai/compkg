package recordcallback

import (
	"context"
	"encoding/base64"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/sidchai/compkg/pkg/encrypt"
	"github.com/sidchai/compkg/pkg/timex"
	"github.com/sidchai/compkg/pkg/upload"
)

// fakeStorage 仅模拟本地预签名结果，不使用真实对象存储。
type fakeStorage struct {
	upload.Oss
	fail  bool
	calls []string
}

func (f *fakeStorage) GetPresignedURL(raw string) (string, error) {
	f.calls = append(f.calls, raw)
	if f.fail {
		return "", errors.New("模拟签名失败")
	}
	return raw + "?q-sign-time=1800000000%3B1800003600", nil
}

func TestAudioFiles(t *testing.T) {
	for _, tc := range []struct {
		name   string
		source Source
		want   [5]string
	}{
		{"录音开始", Source{Name: "a"}, [5]string{}},
		{"普通", Source{Original: "a"}, [5]string{"a"}},
		{"变声", Source{Original: "a", Transformed: "t"}, [5]string{"a", "", "", "", "t"}},
		{"分离完成", Source{Original: "a", Stereo: "s", Worker: "w", Other: "o"}, [5]string{"s", "a", "w", "o"}},
		{"部分分离", Source{Original: "a", Stereo: "s", Worker: "w"}, [5]string{"a"}},
		{"混合结果", Source{Original: "a", Stereo: "s", Worker: "w", Other: "o", Transformed: "t"}, [5]string{"a"}},
		{"双声道", Source{Original: "a", Stereo: "s", Right: "r"}, [5]string{"s", "a", "", "r"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			item := NewItem(Item{Seq: 1, EndMark: 1}, 1800000000, 1800000010, tc.source)
			got := [5]string{item.FileUrl, item.LeftFileUrl, item.LeftChannelFileUrl, item.RightChannelFileUrl, item.TransformedFileUrl}
			if got != tc.want || item.SliceMark == nil || *item.SliceMark != 0 || item.StartTime == "" || item.StopTime == "" {
				t.Fatalf("产物或切片标志异常 %v", got)
			}
		})
	}
}

func TestAudioPolicy(t *testing.T) {
	const original = "https://bucket.invalid/a.mp3"
	raw := Item{FileUrl: original, AudioFileExpirationTime: "旧过期时间"}
	for _, tc := range []struct {
		name         string
		enable       bool
		temp, legacy int
		want         string
		wantTemp     bool
	}{
		{"总开关关闭", false, 1, 1, original, false},
		{"原始地址", true, 0, 0, original, false},
		{"旧域名长期", true, 0, 1, "https://cdn.invalid/a.mp3", false},
		{"临时签名", true, 1, 0, original, true},
		{"旧域名临时", true, 1, 1, "https://cdn.invalid/a.mp3", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			storage := &fakeStorage{}
			r := linkResolver{cfg: Config{EnablePresignedURL: tc.enable, CDNHost: "https://cdn.invalid"},
				policy: policy{TemporaryLinkSwitch: tc.temp, CdnSwitch: tc.legacy}, storage: storage}
			item, err := r.render(context.Background(), raw)
			if err != nil {
				t.Fatal(err)
			}
			want, exp := tc.want, ""
			if tc.wantTemp {
				want += "?q-sign-time=1800000000%3B1800003600"
				exp = timex.GetTimeByTimestamp(1800003600)
			}
			if item.FileUrl != want || item.AudioFileExpirationTime != exp || (len(storage.calls) > 0) != tc.wantTemp {
				t.Fatal("链接或有效期与开关不符")
			}
		})
	}
}

func TestAudioEncryptionAndFailure(t *testing.T) {
	key := strings.Repeat("x", 16)
	r := linkResolver{policy: policy{EncryptStatus: 1, EncryptKey: key}}
	src := Item{FileUrl: "a", LeftFileUrl: "b", LeftChannelFileUrl: "c", RightChannelFileUrl: "d", TransformedFileUrl: "e"}
	a, err := r.render(context.Background(), src)
	if err != nil {
		t.Fatal(err)
	}
	b, err := r.render(context.Background(), src)
	if err != nil || a.FileUrl == b.FileUrl {
		t.Fatal("重复投递应独立加密")
	}
	cipher := encrypt.AesGcm{Key: []byte(key)}
	for i, value := range []string{a.FileUrl, a.LeftFileUrl, a.LeftChannelFileUrl, a.RightChannelFileUrl, a.TransformedFileUrl} {
		decoded, err := base64.StdEncoding.DecodeString(value)
		if err != nil {
			t.Fatal(err)
		}
		plain, err := cipher.Decrypt(decoded)
		if err != nil || plain != "abcde"[i:i+1] {
			t.Fatal("文件地址须且仅须加密一次")
		}
	}
	r.EncryptKey = ""
	if got, err := r.render(context.Background(), src); err == nil || got != nil {
		t.Fatal("企业开启加密时不得回退明文")
	}
	r.cfg.EnablePresignedURL = true
	r.policy = policy{TemporaryLinkSwitch: 1}
	r.storage = &fakeStorage{fail: true}
	if got, err := r.render(context.Background(), src); err == nil || got != nil {
		t.Fatal("临时签名失败时不得发出永久链")
	}
}

func TestAudioCacheAndExpiry(t *testing.T) {
	const now int64 = 1800000000
	if !cacheMatches(0, now, 0) || cacheMatches(now+90, now, 0) || cacheMatches(0, now, 60) ||
		cacheMatches(now+59, now, 60) || cacheMatches(now+3601, now, 60) || !cacheMatches(now+120, now, 60) {
		t.Fatal("永久和临时缓存或新旧有效期被混用")
	}
	start := time.Unix(now, 0).UTC().Format("20060102T150405Z")
	if storageExpiry("https://s.invalid/a?X-Amz-Date="+start+"&X-Amz-Expires=60", 0) != now+60 ||
		storageExpiry("https://s.invalid/a?Expires=1800000000", 0) != now || storageExpiry("https://s.invalid/a", now) != now {
		t.Fatal("存储签名截止时间计算错误")
	}
}

func TestAudioPost(t *testing.T) {
	const body = `{"callback":"AUDIO_INFORM","data":[]}`
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		b, _ := io.ReadAll(req.Body)
		if string(b) != body || req.Method != "POST" || req.Header.Get("Content-Type") != "application/json" ||
			req.Header.Get("Authorization") != "fixture" || req.Header.Get("User-Agent") != "fixture-agent" {
			t.Error("回调请求与待记录内容不符")
		}
		w.WriteHeader(http.StatusAccepted)
	}))
	defer srv.Close()
	resp, err := Post(srv.URL, body, map[string]string{"Authorization": "fixture", "User-Agent": "fixture-agent"}, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusAccepted {
		t.Fatal("没有保留实际状态码")
	}
}

// TestAudioSignStatus 只提取固定错误格式中的 HTTP 状态码。
func TestAudioSignStatus(t *testing.T) {
	if signStatus(errors.New("cdn sign: unexpected status 503: fixture")) != 503 ||
		signStatus(errors.New("connection failed: 503")) != 0 {
		t.Fatal("CDN 降级日志状态识别错误")
	}
}
