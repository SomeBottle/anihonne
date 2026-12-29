package main

import (
	"flag"
	"io"
	"path/filepath"
	"testing"
)

// setSearchTestEnv 为配置解析测试设置完整的 ANIHONNE_* 环境变量
// t 是当前测试，测试结束后自动恢复原环境
// 返回值依次为环境数据目录、命令行覆盖目录和命令行数据库路径
func setSearchTestEnv(t *testing.T) (string, string, string) {
	t.Helper()
	dataDir := filepath.Join(t.TempDir(), "env-data")
	flagDir := filepath.Join(t.TempDir(), "flag-data")
	flagDB := filepath.Join(flagDir, "flag.db")
	t.Setenv("ANIHONNE_DATA_DIR", dataDir)
	t.Setenv("ANIHONNE_DATA_DB_FILE", "")
	t.Setenv("ANIHONNE_SEARCH_LISTEN", "127.0.0.1:18080")
	t.Setenv("ANIHONNE_SEARCH_QUERY_PAGINATION_LIMIT", "7")
	t.Setenv("ANIHONNE_SEARCH_TAGS_PAGINATION_LIMIT", "33")
	t.Setenv("ANIHONNE_SEARCH_IMAGE_BASE_URL", "https://cdn.example/base/")
	t.Setenv("ANIHONNE_SEARCH_QUERY_WINDOW_SIZE", "12")
	t.Setenv("ANIHONNE_SEARCH_QUERY_RATE_LIMIT", "9")
	return dataDir, flagDir, flagDB
}

// TestSearchConfigFromEnvAndFlags 验证 search 的环境变量读取、命令行覆盖和默认数据库路径
func TestSearchConfigFromEnvAndFlags(t *testing.T) {
	_, flagDir, flagDB := setSearchTestEnv(t)
	cfg, err := loadConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "127.0.0.1:18080" || cfg.QueryPaginationLimit != 7 || cfg.TagsPaginationLimit != 33 ||
		cfg.QueryWindowSeconds != 12 || cfg.QueryRateLimit != 9 {
		t.Fatalf("环境变量解析结果不正确: %+v", cfg)
	}
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerFlags(fs, cfg)
	err = fs.Parse([]string{
		"--listen", "127.0.0.1:19090", "--data-dir", flagDir,
		"--data-db-file", flagDB, "--query-pagination-limit", "5",
		"--tags-pagination-limit", "15", "--image-base-url", "https://img.example/root/",
		"--query-window-size", "30", "--query-rate-limit", "20",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.finalize(); err != nil {
		t.Fatal(err)
	}
	if cfg.ListenAddr != "127.0.0.1:19090" || cfg.DataDir != flagDir || cfg.DBFile != flagDB ||
		cfg.QueryPaginationLimit != 5 || cfg.TagsPaginationLimit != 15 || cfg.QueryWindowSeconds != 30 ||
		cfg.QueryRateLimit != 20 || cfg.ImageBaseURL != "https://img.example/root" {
		t.Fatalf("命令行覆盖或路径规范化不正确: %+v", cfg)
	}
}

// TestSearchConfigValidation 验证非法数值、URL 和空监听地址都会被拒绝
func TestSearchConfigValidation(t *testing.T) {
	base := func() *config {
		return &config{
			ListenAddr: ":8080", DataDir: t.TempDir(), QueryPaginationLimit: 10, TagsPaginationLimit: 100,
			QueryWindowSeconds: 60, QueryRateLimit: 60,
		}
	}
	if cfg := base(); cfg.finalize() != nil {
		t.Fatal("合法默认配置不应报错")
	} else if cfg.DBFile != filepath.Join(cfg.DataDir, "db", "anihonne.db") {
		t.Fatalf("默认数据库路径 = %q", cfg.DBFile)
	}
	mutators := []func(*config){
		func(c *config) { c.ListenAddr = "" },
		func(c *config) { c.QueryPaginationLimit = 0 },
		func(c *config) { c.TagsPaginationLimit = 0 },
		func(c *config) { c.QueryWindowSeconds = 0 },
		func(c *config) { c.QueryRateLimit = 0 },
		func(c *config) { c.ImageBaseURL = "ftp://example.com" },
		func(c *config) { c.ImageBaseURL = "https://example.com/base?x=1" },
		func(c *config) { c.ImageBaseURL = "https://example.com/base#frag" },
	}
	for index, mutate := range mutators {
		cfg := base()
		mutate(cfg)
		if err := cfg.finalize(); err == nil {
			t.Errorf("第 %d 个非法配置应被拒绝", index)
		}
	}
	t.Setenv("ANIHONNE_SEARCH_QUERY_RATE_LIMIT", "not-a-number")
	if _, err := loadConfigFromEnv(); err == nil {
		t.Fatal("非整数环境变量应返回错误")
	}
}
