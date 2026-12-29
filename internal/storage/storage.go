// Package storage 定义图像存储抽象，并提供本地目录与 S3 兼容对象存储实现
package storage

import (
	"context"
	"fmt"
	"io"
	"path"
	"path/filepath"
	"strings"
)

// Config 是创建图像存储所需的全部配置
type Config struct {
	// Type 只能是 local 或 s3
	Type string
	// LocalRoot 是 local 模式下图像相对路径的根目录
	LocalRoot string
	// S3 保存 S3 模式下的连接参数
	S3 S3Config
}

// S3Config 描述 S3 兼容对象存储的连接和鉴权参数
type S3Config struct {
	// Endpoint 是包含 http/https 协议的服务地址
	Endpoint string
	// Region 是可选的存储桶区域
	Region string
	// Bucket 是目标存储桶名称
	Bucket string
	// AccessKey 是访问密钥 ID
	AccessKey string
	// SecretKey 是与访问密钥配套的私钥
	SecretKey string
	// SessionToken 是可选临时会话令牌
	SessionToken string
	// PathStyleAccess 为 true 时使用路径风格访问存储桶
	PathStyleAccess bool
}

// Store 是 catalog 对图像存储的最小操作集合
// 所有 key 都是使用正斜杠分隔、相对于数据目录或存储桶根部的路径
type Store interface {
	// Put 将 data 完整写入 key，已存在时覆盖，contentType 用于对象存储的媒体类型元数据
	Put(ctx context.Context, key string, data []byte, contentType string) error
	// Exists 判断 key 对应的图像是否已经存在，ctx 用于取消远程请求
	Exists(ctx context.Context, key string) (bool, error)
	// Open 以只读流打开 key，调用方负责关闭返回的 ReadCloser
	Open(ctx context.Context, key string) (io.ReadCloser, error)
	// Delete 删除 key，key 不存在时也返回 nil，ctx 用于取消远程请求
	Delete(ctx context.Context, key string) error
}

// New 根据 cfg 中的类型创建本地或 S3 存储实现
func New(cfg Config) (Store, error) {
	switch cfg.Type {
	case "local":
		if cfg.LocalRoot == "" {
			return nil, fmt.Errorf("本地存储根目录不能为空")
		}
		return &localStore{root: cfg.LocalRoot}, nil
	case "s3":
		return newS3Store(cfg.S3)
	default:
		return nil, fmt.Errorf("不支持的图像存储类型 %q，只支持 local 或 s3", cfg.Type)
	}
}

// validKey 清理并校验相对存储路径，拒绝绝对路径和向上穿越目录的路径
func validKey(key string) (string, error) {
	if key == "" {
		return "", fmt.Errorf("存储路径不能为空")
	}
	cleaned := cleanKey(key)
	if cleaned == ".." || len(cleaned) > 1 && cleaned[0] == '/' ||
		len(cleaned) >= 3 && cleaned[:3] == "../" {
		return "", fmt.Errorf("非法的存储路径 %q", key)
	}
	if strings.ContainsRune(cleaned, ':') || filepath.IsAbs(filepath.FromSlash(cleaned)) ||
		filepath.VolumeName(filepath.FromSlash(cleaned)) != "" {
		return "", fmt.Errorf("非法的存储路径 %q", key)
	}
	if cleaned == "." || cleaned == "" {
		return "", fmt.Errorf("非法的存储路径 %q", key)
	}
	return cleaned, nil
}

// cleanKey 统一分隔符并消除路径中的重复斜杠和 . 段
// key 是调用方传入的存储路径
func cleanKey(key string) string {
	return path.Clean(strings.ReplaceAll(key, "\\", "/"))
}
