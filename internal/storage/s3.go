package storage

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/minio/minio-go/v7"
	"github.com/minio/minio-go/v7/pkg/credentials"
)

// s3Store 使用 MinIO 客户端访问任意兼容 S3 协议的对象存储
type s3Store struct {
	// client 是已经完成鉴权配置的 S3 客户端
	client *minio.Client
	// bucket 是保存图像的存储桶
	bucket string
}

// newS3Store 解析 S3 配置并创建客户端，此过程不会访问网络
// cfg 是连接地址、存储桶和鉴权信息
func newS3Store(cfg S3Config) (Store, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("S3 存储桶不能为空")
	}
	if cfg.AccessKey == "" || cfg.SecretKey == "" {
		return nil, fmt.Errorf("S3 访问密钥和私钥不能为空")
	}
	endpoint, err := url.Parse(strings.TrimSpace(cfg.Endpoint))
	if err != nil || endpoint.Scheme == "" || endpoint.Host == "" {
		return nil, fmt.Errorf("S3 Endpoint 必须是包含协议的完整 URL")
	}
	if endpoint.Scheme != "http" && endpoint.Scheme != "https" {
		return nil, fmt.Errorf("S3 Endpoint 只支持 http 或 https")
	}
	if endpoint.Path != "" && endpoint.Path != "/" {
		return nil, fmt.Errorf("S3 Endpoint 不能包含路径")
	}
	lookup := minio.BucketLookupAuto
	if cfg.PathStyleAccess {
		lookup = minio.BucketLookupPath
	}
	client, err := minio.New(endpoint.Host, &minio.Options{
		Creds:        credentials.NewStaticV4(cfg.AccessKey, cfg.SecretKey, cfg.SessionToken),
		Secure:       endpoint.Scheme == "https",
		Region:       cfg.Region,
		BucketLookup: lookup,
	})
	if err != nil {
		return nil, fmt.Errorf("创建 S3 客户端: %w", err)
	}
	return &s3Store{client: client, bucket: cfg.Bucket}, nil
}

// Put 将完整图像上传到 S3 对象存储
// ctx 用于取消上传请求
// key 是对象在存储桶内的相对路径
// data 是完整文件内容
// contentType 是写入对象元数据的 MIME 类型
func (s *s3Store) Put(ctx context.Context, key string, data []byte, contentType string) error {
	cleaned, err := validKey(key)
	if err != nil {
		return err
	}
	_, err = s.client.PutObject(ctx, s.bucket, cleaned, bytes.NewReader(data), int64(len(data)), minio.PutObjectOptions{
		ContentType: contentType,
	})
	if err != nil {
		return fmt.Errorf("上传 S3 图像对象: %w", err)
	}
	return nil
}

// Exists 通过 HEAD 请求判断对象是否存在
// ctx 用于取消远程请求
// key 是对象在存储桶内的相对路径
func (s *s3Store) Exists(ctx context.Context, key string) (bool, error) {
	cleaned, err := validKey(key)
	if err != nil {
		return false, err
	}
	_, err = s.client.StatObject(ctx, s.bucket, cleaned, minio.StatObjectOptions{})
	if isS3NotFound(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("检查 S3 图像对象: %w", err)
	}
	return true, nil
}

// Open 返回 S3 对象的读取流，真实网络错误会在读取时暴露
// ctx 用于取消获取对象及后续读取请求
// key 是对象在存储桶内的相对路径
func (s *s3Store) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	cleaned, err := validKey(key)
	if err != nil {
		return nil, err
	}
	object, err := s.client.GetObject(ctx, s.bucket, cleaned, minio.GetObjectOptions{})
	if err != nil {
		return nil, fmt.Errorf("获取 S3 图像对象: %w", err)
	}
	return object, nil
}

// Delete 删除 S3 图像对象，S3 对不存在的对象删除也会返回成功
// ctx 用于取消删除请求
// key 是对象在存储桶内的相对路径
func (s *s3Store) Delete(ctx context.Context, key string) error {
	cleaned, err := validKey(key)
	if err != nil {
		return err
	}
	if err := s.client.RemoveObject(ctx, s.bucket, cleaned, minio.RemoveObjectOptions{}); err != nil {
		return fmt.Errorf("删除 S3 图像对象: %w", err)
	}
	return nil
}

// isS3NotFound 判断 MinIO 返回的错误是否表示对象或存储桶不存在
// err 是 MinIO 客户端返回的错误，可为 nil
func isS3NotFound(err error) bool {
	if err == nil {
		return false
	}
	response := minio.ToErrorResponse(err)
	if response.StatusCode == http.StatusNotFound {
		return true
	}
	switch response.Code {
	case "NoSuchKey", "NoSuchObject", "NoSuchBucket", "NotFound":
		return true
	}
	return false
}
