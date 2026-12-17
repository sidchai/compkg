package recordcallback

import (
	"context"
	"errors"
	"log"
	"net/url"
	"strconv"
	"strings"
	"time"

	"github.com/sidchai/compkg/pkg/cdn"
	"github.com/sidchai/compkg/pkg/encrypt"
	"github.com/sidchai/compkg/pkg/timex"
	"github.com/sidchai/compkg/pkg/upload"
	"gorm.io/gorm"
)

// Config 仅包含本服务运行配置。企业策略在每次投递前从主库读取。
type Config struct {
	EnablePresignedURL                  bool
	CDN                                 *cdn.Client
	CDNHost, Platform, Endpoint, Bucket string
	AccessKey, SecretKey                string `json:"-"`
}

type policy struct {
	AudioFileExpirationTime                      int
	CdnSwitch, SsyCdnSwitch, TemporaryLinkSwitch int
	EncryptStatus                                int
	EncryptKey                                   string `json:"-"`
}

// Build 对每次客户投递重新取企业策略，避免旧签名或上次密文被再次加工。
func Build(ctx context.Context, db *gorm.DB, accountID int64, raw Item, cfg Config) (*Item, error) {
	if accountID <= 0 {
		return nil, errors.New("缺少录音所属企业")
	}
	if raw.FileUrl == "" {
		// 开始通知不依赖签名服务，不能误带完成阶段的链接。
		raw.SetFiles(Source{Name: raw.FileName})
		return &raw, nil
	}
	var p policy
	db = db.WithContext(ctx)
	// 只查所需字段，读取失败时不能把零值当作关闭加密和临时链接。
	if err := db.Table("account").
		Select("audio_file_expiration_time, cdn_switch, ssy_cdn_switch, temporary_link_switch, encrypt_status, encrypt_key").
		Where("id = ? AND status = 0", accountID).Take(&p).Error; err != nil {
		return nil, errors.New("读取录音回调企业配置失败")
	}
	resolver := linkResolver{cfg: cfg, policy: p, db: db, accountID: accountID}
	return resolver.render(ctx, raw)
}

// linkResolver 每次投递独立持有存储客户端，不跨租户复用带有过期时间的配置。
type linkResolver struct {
	cfg Config
	policy
	db        *gorm.DB
	accountID int64
	storage   upload.Oss
}

// render 主文件和所有附属文件分别签名，只使用主文件的实际过期时间。
func (r *linkResolver) render(ctx context.Context, item Item) (*Item, error) {
	item.AudioFileExpirationTime = ""
	if r.AudioFileExpirationTime <= 0 {
		r.AudioFileExpirationTime = 24
	}
	cipher := encrypt.AesGcm{Key: []byte(r.EncryptKey)}
	for _, field := range []*string{&item.FileUrl, &item.LeftChannelFileUrl, &item.RightChannelFileUrl, &item.LeftFileUrl, &item.TransformedFileUrl} {
		if *field == "" {
			continue
		}
		link, expires, err := r.resolve(ctx, *field)
		if err != nil {
			return nil, err
		}
		if field == &item.FileUrl && expires > 0 {
			item.AudioFileExpirationTime = timex.GetTimeByTimestamp(expires)
		}
		if r.EncryptStatus == 1 {
			// 每个非空地址使用独立随机 nonce。密钥缺失或无效时不下发明文。
			link, err = cipher.Encrypt(link)
			if err != nil {
				return nil, errors.New("录音回调地址加密失败")
			}
		}
		*field = link
	}
	return &item, nil
}

// resolve 先尝试 SSY CDN，再按企业临时链接策略降级。永久链接不附带过期时间。
func (r *linkResolver) resolve(ctx context.Context, original string) (string, int64, error) {
	if !r.cfg.EnablePresignedURL {
		return original, 0, nil
	}
	temporary := r.TemporaryLinkSwitch != 0
	if r.SsyCdnSwitch == 1 && r.cfg.CDN != nil {
		minutes := 0
		if temporary {
			minutes = r.AudioFileExpirationTime * 60
		}
		link, exp, status := r.cdnLink(original, minutes)
		if link != "" {
			return link, exp, nil
		}
		// 仅记录状态码和降级分支，签名服务的错误原文可能包含地址及响应正文。
		log.Printf("[record_callback] CDN 签名未成功，按企业开关降级 status=%d temporary=%t", status, temporary)
		if !temporary {
			return original, 0, nil
		}
	}
	endpoint, link := r.cfg.Endpoint, original
	if r.CdnSwitch == 1 {
		host, err := url.Parse(r.cfg.CDNHost)
		file, fileErr := url.Parse(original)
		if err == nil && host.Host != "" && fileErr == nil && file.Host != "" {
			endpoint, file.Host = r.cfg.CDNHost, host.Host
			link = file.String()
		}
	}
	if !temporary {
		return link, 0, nil
	}
	// 不复用列表接口按 eventId 缓存的旧链接，其签名可能来自上一次企业配置。
	seconds := int64(r.AudioFileExpirationTime) * 3600
	if r.storage == nil {
		r.storage = upload.GetPlatform(r.cfg.Platform)
		if r.storage == nil {
			return "", 0, errors.New("录音回调存储平台未配置")
		}
		r.storage.NewClient(ctx, upload.WithEndpoint(endpoint), upload.WithAccessKeyId(r.cfg.AccessKey),
			upload.WithSecretAccessKey(r.cfg.SecretKey), upload.WithBucketName(r.cfg.Bucket), upload.WithExpires(seconds))
	}
	started := time.Now().Unix()
	signed, err := r.storage.GetPresignedURL(link)
	if err != nil || signed == "" || signed == link {
		return "", 0, errors.New("录音回调临时链接签发失败")
	}
	return signed, storageExpiry(signed, started+seconds), nil
}

// cdnLink 只使用当前企业可用、有效期匹配的缓存。签名不可用时立即回退，不阻塞消息消费。
func (r *linkResolver) cdnLink(original string, minutes int) (string, int64, int) {
	path := cdn.ExtractCdnPath(original)
	if path == "" {
		return "", 0, 0
	}
	var cached struct {
		URL    string `gorm:"column:cdn_access_url"`
		Expiry int64  `gorm:"column:cdn_expiry_time"`
	}
	now := time.Now().Unix()
	if r.db.Table("cdn_file_cache").Select("cdn_access_url, cdn_expiry_time").
		Where("cdn_path = ? AND account_id IN (0, ?) AND cdn_status = ? AND status = 0", path, r.accountID, "success").
		Limit(1).Find(&cached).Error == nil && cached.URL != "" && cacheMatches(cached.Expiry, now, minutes) {
		return cached.URL, cached.Expiry, 0
	}
	resp, err := r.cfg.CDN.Sign(path, minutes)
	if err != nil {
		return "", 0, signStatus(err)
	}
	if resp == nil || resp.AccessUrl == "" || resp.Status == "error" {
		return "", 0, 0
	}
	// CDN 返回的有效期优先。临时链接开启时不接受永久签名。
	if resp.ExpiryMinutes <= 0 {
		if minutes > 0 {
			return "", 0, 0
		}
		return resp.AccessUrl, 0, 0
	}
	return resp.AccessUrl, time.Now().Unix() + int64(resp.ExpiryMinutes)*60, 0
}

// signStatus 从 CDN 客户端约定的错误中提取 HTTP 状态，未收到有效响应时返回 0。
func signStatus(err error) int {
	switch {
	case errors.Is(err, cdn.ErrFileNotFound):
		return 404
	case errors.Is(err, cdn.ErrUnauthorized):
		return 401
	case errors.Is(err, cdn.ErrForbidden):
		return 403
	case errors.Is(err, cdn.ErrBadRequest):
		return 400
	case errors.Is(err, cdn.ErrQueueFull):
		return 429
	case errors.Is(err, cdn.ErrDiskFull):
		return 507
	}
	// 其他状态由现有 CDN 客户端以带响应正文的错误返回，只取固定前缀后的数字。
	if text, ok := strings.CutPrefix(err.Error(), "cdn sign: unexpected status "); ok {
		code, _, _ := strings.Cut(text, ":")
		if n, err := strconv.Atoi(code); err == nil && n >= 100 && n < 600 {
			return n
		}
	}
	return 0
}

// cacheMatches 切换临时链接开关或缩短有效期后，排除旧策略的链接。
func cacheMatches(expiry, now int64, minutes int) bool {
	if minutes == 0 {
		return expiry == 0
	}
	return expiry > now+60 && expiry <= now+int64(minutes)*60
}

// storageExpiry 优先采用签名中包含的截止时间；未携带时用本次签名时间和传给 SDK 的秒数。
func storageExpiry(link string, fallback int64) int64 {
	u, err := url.Parse(link)
	if err != nil {
		return fallback
	}
	q := u.Query()
	if _, end, ok := strings.Cut(q.Get("q-sign-time"), ";"); ok {
		if ts, err := strconv.ParseInt(end, 10, 64); err == nil && ts > 0 {
			return ts
		}
	}
	if ts, err := strconv.ParseInt(q.Get("Expires"), 10, 64); err == nil && ts > 0 {
		return ts
	}
	start, err := time.Parse("20060102T150405Z", q.Get("X-Amz-Date"))
	if err == nil {
		if seconds, err := strconv.ParseInt(q.Get("X-Amz-Expires"), 10, 64); err == nil && seconds > 0 {
			return start.Unix() + seconds
		}
	}
	return fallback
}
