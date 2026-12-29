package main

import (
	"fmt"
	"os"
	"path/filepath"
)

// writeFileAtomic 通过同目录临时文件、同步落盘和原子重命名写入完整文件
// target 是最终文件路径，父目录不存在时会自动创建
// data 是要写入的完整内容
// perm 是目标文件的权限位
func writeFileAtomic(target string, data []byte, perm os.FileMode) error {
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return fmt.Errorf("创建文件目录: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".anihonne-*")
	if err != nil {
		return fmt.Errorf("创建临时文件: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入临时文件: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置临时文件权限: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("同步临时文件: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭临时文件: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("替换目标文件: %w", err)
	}
	return nil
}
