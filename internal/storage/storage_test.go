package storage

import (
	"bytes"
	"context"
	"io"
	"testing"
)

// TestLocalStoreLifecycle 验证本地存储的写入、覆盖、存在检查、读取和幂等删除
func TestLocalStoreLifecycle(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	store, err := New(Config{Type: "local", LocalRoot: root})
	if err != nil {
		t.Fatal(err)
	}
	key := "pictures/2024/1/demo.jpg"
	exists, err := store.Exists(ctx, key)
	if err != nil || exists {
		t.Fatalf("初始 Exists = %v, %v，期望 false, nil", exists, err)
	}
	if err := store.Put(ctx, key, []byte("first"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	if err := store.Put(ctx, key, []byte("second"), "image/jpeg"); err != nil {
		t.Fatal(err)
	}
	exists, err = store.Exists(ctx, key)
	if err != nil || !exists {
		t.Fatalf("写入后 Exists = %v, %v", exists, err)
	}
	reader, err := store.Open(ctx, key)
	if err != nil {
		t.Fatal(err)
	}
	data, err := io.ReadAll(reader)
	_ = reader.Close()
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(data, []byte("second")) {
		t.Fatalf("读取内容 = %q，期望 second", data)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatal(err)
	}
	if err := store.Delete(ctx, key); err != nil {
		t.Fatalf("重复删除不应报错: %v", err)
	}
}

// TestStoreRejectsTraversal 验证本地与 S3 共用的 key 校验拒绝路径穿越
func TestStoreRejectsTraversal(t *testing.T) {
	store, err := New(Config{Type: "local", LocalRoot: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"", "../outside.jpg", "pictures/../../outside.jpg", "..\\outside.jpg", "/absolute.jpg"} {
		if err := store.Put(context.Background(), key, []byte("x"), "image/jpeg"); err == nil {
			t.Errorf("Put(%q) 应该被拒绝", key)
		}
	}
}

// TestS3ConfigValidation 验证创建 S3 存储时在访问网络前检查必填字段和 Endpoint
func TestS3ConfigValidation(t *testing.T) {
	base := S3Config{
		Endpoint: "https://s3.example.com", Bucket: "shots",
		AccessKey: "access", SecretKey: "secret",
	}
	if _, err := newS3Store(base); err != nil {
		t.Fatalf("合法配置创建失败: %v", err)
	}
	bad := []S3Config{
		{},
		{Endpoint: "not-a-url", Bucket: "shots", AccessKey: "a", SecretKey: "s"},
		{Endpoint: "https://s3.example.com/path", Bucket: "shots", AccessKey: "a", SecretKey: "s"},
		{Endpoint: "https://s3.example.com", Bucket: "shots"},
	}
	for _, cfg := range bad {
		if _, err := newS3Store(cfg); err == nil {
			t.Errorf("newS3Store(%+v) 应该报错", cfg)
		}
	}
}

// TestNewRejectsUnknownType 验证存储工厂拒绝未知存储类型
func TestNewRejectsUnknownType(t *testing.T) {
	if _, err := New(Config{Type: "ftp"}); err == nil {
		t.Fatal("未知存储类型应该报错")
	}
}
