package storage

import (
	"context"
	"fmt"
	"io"
	"os"
	"path/filepath"
)

// localStore 将对象保存为 root 目录下的普通文件
type localStore struct {
	// root 是相对路径所对应的本地根目录
	root string
}

// path 将已校验的存储 key 转换为本地绝对安全的文件路径
// key 是使用正斜杠的相对存储路径
func (s *localStore) path(key string) (string, error) {
	cleaned, err := validKey(key)
	if err != nil {
		return "", err
	}
	return filepath.Join(s.root, filepath.FromSlash(cleaned)), nil
}

// Put 通过同目录临时文件加原子重命名写入图像，避免中断后留下半张图片
// ctx 用于在写入前后响应取消信号
// key 是相对存储路径
// data 是完整文件内容
// contentType 在本地存储中不参与写入，保留它是为了满足 Store 接口
func (s *localStore) Put(ctx context.Context, key string, data []byte, contentType string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := s.path(key)
	if err != nil {
		return err
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建图像目录: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".anihonne-*")
	if err != nil {
		return fmt.Errorf("创建图像临时文件: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入图像: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("同步图像: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭图像临时文件: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("保存图像: %w", err)
	}
	return nil
}

// Exists 判断 key 对应的普通文件是否存在
// ctx 用于在操作开始前响应取消信号
// key 是相对存储路径
func (s *localStore) Exists(ctx context.Context, key string) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, err
	}
	target, err := s.path(key)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(target)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("检查图像是否存在: %w", err)
	}
	return info.Mode().IsRegular(), nil
}

// Open 打开 key 对应的本地图像供调用方读取
// ctx 用于在打开文件前响应取消信号
// key 是相对存储路径
func (s *localStore) Open(ctx context.Context, key string) (io.ReadCloser, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	target, err := s.path(key)
	if err != nil {
		return nil, err
	}
	file, err := os.Open(target)
	if err != nil {
		return nil, fmt.Errorf("打开图像: %w", err)
	}
	return file, nil
}

// Delete 删除 key 对应的本地图像，文件不存在时视为已经删除
// ctx 用于在删除前响应取消信号
// key 是相对存储路径
func (s *localStore) Delete(ctx context.Context, key string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	target, err := s.path(key)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("删除图像: %w", err)
	}
	return nil
}
