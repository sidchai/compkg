package impl

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/cloudwego/hertz/pkg/common/hlog"
	"github.com/sidchai/compkg/pkg/logger"
	"github.com/sidchai/compkg/pkg/upload"
	"github.com/sidchai/compkg/pkg/util"
	"github.com/volcengine/ve-tos-golang-sdk/v2/tos"
	"github.com/volcengine/ve-tos-golang-sdk/v2/tos/enum"
)

// 同一 endpoint+ak+region 复用 Client，避免每条上传新建连接池
var volcClientCache sync.Map

type VolcEngineTos struct {
	ETag            string
	FileSize        int64
	Catalogue       string
	IsTime          bool
	bucketName      string
	objectKey       string
	tosClient       *tos.ClientV2
	IsCustomStorage bool
	endpoint        string
	expires         int64
}

// GetPresignedURL 生成对象的预签名 GET 链接。
// path 兼容上传返回的 https://{bucket}.{endpoint}/{key}、Delete 使用的 voldtos://{bucket}/{key}，以及裸 key。
// key 必须是真实 UTF-8 路径：SDK 用 url.URL 再编码，已百分号编码的 key 会变成 %25，TOS 侧 NoSuchKey。
// Expires 未配置或 <=0 时兜底 3600 秒。TOS 侧上限 7 天（604800 秒），超出不在这里截断。
func (v *VolcEngineTos) GetPresignedURL(path string) (string, error) {
	if v.tosClient == nil {
		return "", errors.New("tosClient is nil")
	}
	key := v.objectKeyFromURL(path)
	if key == "" {
		return "", errors.New("object key is empty")
	}
	expires := v.expires
	if expires <= 0 {
		expires = 3600
	}
	output, err := v.tosClient.PreSignedURL(&tos.PreSignedURLInput{
		HTTPMethod: enum.HttpMethodGet,
		Bucket:     v.bucketName,
		Key:        key,
		Expires:    expires,
	})
	if err != nil {
		logger.Errorf("VolcEngineTos GetPresignedURL PreSignedURL err:%+v key=%s", err.Error(), key)
		return "", err
	}
	if output == nil || output.SignedUrl == "" {
		return "", errors.New("presigned url is empty")
	}
	return output.SignedUrl, nil
}

// objectKeyFromURL 从完整 URL 或裸 key 得到 object key（UTF-8，已 PathUnescape）。
// 先按当前桶和 endpoint 剥离，避免把 host 当成 key；query 必须丢掉，否则签名参数会被当成对象名。
func (v *VolcEngineTos) objectKeyFromURL(path string) string {
	path = strings.TrimSpace(path)
	if path == "" {
		return ""
	}
	if q := strings.Index(path, "?"); q >= 0 {
		path = path[:q]
	}
	if !strings.Contains(path, "://") {
		return unescapeOSSObjectKey(strings.TrimPrefix(path, "/"))
	}
	endpoint := strings.TrimPrefix(strings.TrimPrefix(v.endpoint, "https://"), "http://")
	endpoint = strings.Trim(endpoint, "/")
	if endpoint != "" && v.bucketName != "" {
		for _, scheme := range []string{"https://", "http://"} {
			prefix := fmt.Sprintf("%s%s.%s/", scheme, v.bucketName, endpoint)
			if strings.HasPrefix(path, prefix) {
				return unescapeOSSObjectKey(strings.TrimPrefix(path, prefix))
			}
		}
	}
	voldtosPrefix := fmt.Sprintf("voldtos://%s/", v.bucketName)
	if v.bucketName != "" && strings.HasPrefix(path, voldtosPrefix) {
		return unescapeOSSObjectKey(strings.TrimPrefix(path, voldtosPrefix))
	}
	u, err := url.Parse(path)
	if err != nil || u.Host == "" {
		return unescapeOSSObjectKey(strings.TrimPrefix(path, "/"))
	}
	raw := u.EscapedPath()
	if raw == "" {
		raw = u.Path
	}
	return unescapeOSSObjectKey(strings.TrimPrefix(raw, "/"))
}

func init() {
	upload.RegisterOss("volcengine-tos", func() upload.Oss { return &VolcEngineTos{} })
}

func (v *VolcEngineTos) NewClient(ctx context.Context, opts ...upload.OssOption) {
	copyOpt := upload.DefaultOssOptions
	po := &copyOpt
	for _, opt := range opts {
		opt.Apply(po)
	}
	// 预签名凭证范围必须是地域。未传 WithRegion 时仍用桶名，避免改变现有上传的签名范围。
	region := po.Region
	if region == "" {
		region = po.BucketName
	}
	tosClient, err := NewClientV2(po.Endpoint, po.AccessKeyId, po.SecretAccessKey, region)
	if err != nil {
		logger.Errorf("AliyunOss NewClient err:%+v", err.Error())
		return
	}
	v.tosClient = tosClient
	v.bucketName = po.BucketName
	v.objectKey = po.ObjectKey
	v.endpoint = po.Endpoint
	v.expires = po.Expires
}

func (v *VolcEngineTos) UploadFileLocal(fileName, fileLocalPath string, _ ...any) (string, error) {
	tosPath := fmt.Sprintf("%s/%s", v.Catalogue, fileName)
	var isObject bool
	if v.objectKey != "" {
		tosPath = fmt.Sprintf("%s/%s/%s", v.objectKey, v.Catalogue, fileName)
		isObject = true
	}
	if v.IsTime {
		if isObject {
			tosPath = fmt.Sprintf("%s/%s/%s/%s", v.objectKey, v.Catalogue, time.Now().Format("2006/01/02"), fileName)
		} else {
			tosPath = fmt.Sprintf("%s/%s/%s", v.Catalogue, time.Now().Format("2006/01/02"), fileName)
		}
	}
	if v.tosClient == nil {
		return "", errors.New("tosClient is nil")
	}
	f, err := os.Open(fileLocalPath)
	if err != nil {
		logger.Errorf("VolcEnginTos UploadFileLocal os.Open err:%+v", err.Error())
		return "", err
	}
	defer f.Close()
	fileInfo, err := f.Stat()
	if err != nil {
		return "", err
	}
	v.FileSize = fileInfo.Size()
	output, err := v.tosClient.PutObjectV2(context.Background(), &tos.PutObjectV2Input{
		PutObjectBasicInput: tos.PutObjectBasicInput{
			Bucket: v.bucketName,
			Key:    tosPath,
		},
		Content: f,
	})
	if err != nil {
		logger.Errorf("VolcEnginTos UploadFileLocal PutObjectV2 err:%+v", err.Error())
		return "", err
	}
	v.ETag = strings.Trim(output.ETag, `"`)
	return fmt.Sprintf("https://%s.%s/%s", v.bucketName, v.endpoint, tosPath), nil
}

func (v *VolcEngineTos) UploadFileIo(fileName string, content io.Reader) (string, error) {
	tosPath := fmt.Sprintf("%s/%s/%s", v.objectKey, v.Catalogue, fileName)
	if v.tosClient == nil {
		return "", errors.New("tosClient is nil")
	}
	_, err := v.tosClient.PutObjectV2(context.Background(), &tos.PutObjectV2Input{
		PutObjectBasicInput: tos.PutObjectBasicInput{
			Bucket: v.bucketName,
			Key:    tosPath,
		},
		Content: content,
	})
	if err != nil {
		logger.Errorf("VolcEnginTos UploadFileIo PutObjectV2 err:%+v", err.Error())
		return "", err
	}

	return fmt.Sprintf("https://%s.%s/%s", v.bucketName, v.endpoint, tosPath), nil
}

func (v *VolcEngineTos) GetETag() string {
	return v.ETag
}

func (v *VolcEngineTos) GetFileSize() int64 {
	return v.FileSize
}

func (v *VolcEngineTos) SetCatalogue(catalogue string) {
	v.Catalogue = catalogue
}

func (v *VolcEngineTos) SetIsTime(isTime bool) {
	v.IsTime = isTime
}

func (v *VolcEngineTos) SetCustomStorage(isCustomStorage bool) {
	v.IsCustomStorage = isCustomStorage
}

// Download 把对象下载到 dataFolder。
// fileUrl 兼容上传返回的 https://{bucket}.{endpoint}/{key}，以及 Delete 使用的 voldtos://{bucket}/{key}。
func (v *VolcEngineTos) Download(fileUrl, fileName, dataFolder string) error {
	if v.tosClient == nil {
		return errors.New("tosClient is nil")
	}
	key := strings.TrimPrefix(fileUrl, fmt.Sprintf("https://%s.%s/", v.bucketName, v.endpoint))
	key = strings.TrimPrefix(key, fmt.Sprintf("voldtos://%s/", v.bucketName))
	if key == "" {
		return errors.New("object key is empty")
	}
	if !util.CheckFolder(dataFolder) {
		if err := os.MkdirAll(dataFolder, os.ModePerm); err != nil {
			logger.Infof("创建目录异常 -> %v", err)
			return err
		}
		logger.Infof("创建成功!")
	}
	file := fmt.Sprintf("%s%s", dataFolder, fileName)
	if _, err := v.tosClient.GetObjectToFile(context.Background(), &tos.GetObjectToFileInput{
		GetObjectV2Input: tos.GetObjectV2Input{
			Bucket: v.bucketName,
			Key:    key,
		},
		FilePath: file,
	}); err != nil {
		logger.Errorf("VolcEngineTos Download GetObjectToFile err:%+v", err.Error())
		return err
	}
	return nil
}

func (v *VolcEngineTos) PutACL(path string) error {
	return nil
}

// CopySelf 火山引擎 TOS 暂未实现深度归档复制（保留接口兼容）
func (v *VolcEngineTos) CopySelf(path string, storageClass string) error {
	return nil
}

func (v *VolcEngineTos) SetTagging(path string, tags map[string]string) error {
	return nil
}

// Delete 删除火山引擎 TOS 对象
// path 为上传时返回的 voldtos://{bucket}/{key}，需剥离前缀得到 key
func (v *VolcEngineTos) Delete(path string) error {
	if v.tosClient == nil {
		return errors.New("tosClient is nil")
	}
	key := strings.TrimPrefix(path, fmt.Sprintf("voldtos://%s/", v.bucketName))
	if _, err := v.tosClient.DeleteObjectV2(context.Background(), &tos.DeleteObjectV2Input{
		Bucket: v.bucketName,
		Key:    key,
	}); err != nil {
		logger.Errorf("VolcEngineTos Delete DeleteObjectV2 err:%+v", err.Error())
		return err
	}
	return nil
}

func NewClientV2(endpoint, accessKey, secretKey, region string) (*tos.ClientV2, error) {
	cacheKey := endpoint + "\x00" + accessKey + "\x00" + region
	if cached, ok := volcClientCache.Load(cacheKey); ok {
		return cached.(*tos.ClientV2), nil
	}
	tosClient, err := tos.NewClientV2(endpoint,
		tos.WithRegion(region),
		tos.WithCredentials(tos.NewStaticCredentials(accessKey, secretKey)),
		tos.WithMaxConnections(256),
		tos.WithIdleConnTimeout(90*time.Second),
	)
	if err != nil {
		hlog.Errorf("VolcEngineTos NewClientV2 err:%+v", err.Error())
		return nil, err
	}
	actual, _ := volcClientCache.LoadOrStore(cacheKey, tosClient)
	return actual.(*tos.ClientV2), nil
}
