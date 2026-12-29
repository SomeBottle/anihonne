package main

import (
	"errors"
	"flag"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// maxSearchPage 是 query 和 tags 两个接口允许的最大页码，避免超大 OFFSET 拖慢数据库
const maxSearchPage = 200000

// config 是 search HTTP 服务的运行参数
type config struct {
	// ListenAddr 是 HTTP 服务监听地址，如 :8080
	ListenAddr string
	// DataDir 是共享数据目录，用于在未显式配置数据库文件时计算默认路径
	DataDir string
	// DBFile 是 SQLite 数据库文件路径
	DBFile string
	// QueryPaginationLimit 是 /v1/query 每页返回的条目数
	QueryPaginationLimit int
	// TagsPaginationLimit 是 /v1/tags 每页返回的条目数
	TagsPaginationLimit int
	// ImageBaseURL 是公开图像 URL 的 BaseURL，为空时使用数据库中的 image_url
	ImageBaseURL string
	// QueryWindowSeconds 是滑动限频窗口的秒数
	QueryWindowSeconds int
	// QueryRateLimit 是每个 IP 在窗口内允许的最大请求数
	QueryRateLimit int
}

// loadConfigFromEnv 读取 search 的默认配置并解析全部数字环境变量
func loadConfigFromEnv() (*config, error) {
	cfg := &config{
		ListenAddr:           envOr("ANIHONNE_SEARCH_LISTEN", ":8080"),
		DataDir:              envOr("ANIHONNE_DATA_DIR", "./data"),
		DBFile:               os.Getenv("ANIHONNE_DATA_DB_FILE"),
		ImageBaseURL:         os.Getenv("ANIHONNE_SEARCH_IMAGE_BASE_URL"),
		QueryPaginationLimit: 10,
		TagsPaginationLimit:  100,
		QueryWindowSeconds:   60,
		QueryRateLimit:       60,
	}
	values := []struct {
		name        string
		target      *int
		envVariable string
	}{
		{"query-pagination-limit", &cfg.QueryPaginationLimit, "ANIHONNE_SEARCH_QUERY_PAGINATION_LIMIT"},
		{"tags-pagination-limit", &cfg.TagsPaginationLimit, "ANIHONNE_SEARCH_TAGS_PAGINATION_LIMIT"},
		{"query-window-size", &cfg.QueryWindowSeconds, "ANIHONNE_SEARCH_QUERY_WINDOW_SIZE"},
		{"query-rate-limit", &cfg.QueryRateLimit, "ANIHONNE_SEARCH_QUERY_RATE_LIMIT"},
	}
	for _, item := range values {
		raw := os.Getenv(item.envVariable)
		if raw == "" {
			continue
		}
		value, err := strconv.Atoi(strings.TrimSpace(raw))
		if err != nil {
			return nil, fmt.Errorf("解析 %s: %w", item.envVariable, err)
		}
		*item.target = value
	}
	return cfg, nil
}

// envOr 读取指定环境变量，为空时返回 fallback
// name 是环境变量名称
// fallback 是未配置时使用的默认值
func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// registerFlags 注册 search 命令行参数，使命令行可以覆盖环境变量默认值
// fs 是参数集合
// cfg 保存环境变量填充后的默认配置
func registerFlags(fs *flag.FlagSet, cfg *config) {
	fs.StringVar(&cfg.ListenAddr, "listen", cfg.ListenAddr, "HTTP 监听地址（环境变量 ANIHONNE_SEARCH_LISTEN，默认 :8080）")
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "共享数据目录（环境变量 ANIHONNE_DATA_DIR）")
	fs.StringVar(&cfg.DBFile, "data-db-file", cfg.DBFile, "SQLite 数据库文件（环境变量 ANIHONNE_DATA_DB_FILE）")
	fs.IntVar(&cfg.QueryPaginationLimit, "query-pagination-limit", cfg.QueryPaginationLimit, "/v1/query 每页条目数（环境变量 ANIHONNE_SEARCH_QUERY_PAGINATION_LIMIT）")
	fs.IntVar(&cfg.TagsPaginationLimit, "tags-pagination-limit", cfg.TagsPaginationLimit, "/v1/tags 每页条目数（环境变量 ANIHONNE_SEARCH_TAGS_PAGINATION_LIMIT）")
	fs.StringVar(&cfg.ImageBaseURL, "image-base-url", cfg.ImageBaseURL, "公开图像 URL 的 BaseURL（环境变量 ANIHONNE_SEARCH_IMAGE_BASE_URL）")
	fs.IntVar(&cfg.QueryWindowSeconds, "query-window-size", cfg.QueryWindowSeconds, "限频滑动窗口秒数（环境变量 ANIHONNE_SEARCH_QUERY_WINDOW_SIZE）")
	fs.IntVar(&cfg.QueryRateLimit, "query-rate-limit", cfg.QueryRateLimit, "窗口内最大请求数（环境变量 ANIHONNE_SEARCH_QUERY_RATE_LIMIT）")
}

// finalize 在参数解析完成后计算默认数据库路径并校验全部服务配置
func (c *config) finalize() error {
	if strings.TrimSpace(c.ListenAddr) == "" {
		return errors.New("listen 不能为空")
	}
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("data-dir 不能为空")
	}
	absDir, err := filepath.Abs(c.DataDir)
	if err != nil {
		return fmt.Errorf("解析 data-dir: %w", err)
	}
	c.DataDir = absDir
	if strings.TrimSpace(c.DBFile) == "" {
		c.DBFile = filepath.Join(c.DataDir, "db", "anihonne.db")
	} else {
		absDB, err := filepath.Abs(c.DBFile)
		if err != nil {
			return fmt.Errorf("解析 data-db-file: %w", err)
		}
		c.DBFile = absDB
	}
	if c.QueryPaginationLimit < 1 {
		return errors.New("query-pagination-limit 必须大于 0")
	}
	if c.TagsPaginationLimit < 1 {
		return errors.New("tags-pagination-limit 必须大于 0")
	}
	if c.QueryWindowSeconds < 1 {
		return errors.New("query-window-size 必须大于 0")
	}
	if c.QueryRateLimit < 1 {
		return errors.New("query-rate-limit 必须大于 0")
	}
	c.ImageBaseURL = strings.TrimSpace(c.ImageBaseURL)
	if c.ImageBaseURL != "" {
		parsed, err := url.Parse(c.ImageBaseURL)
		if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
			return errors.New("image-base-url 必须是包含 http 或 https 协议的完整 URL")
		}
		if parsed.RawQuery != "" || parsed.Fragment != "" {
			return errors.New("image-base-url 不能包含查询参数或片段")
		}
		c.ImageBaseURL = strings.TrimRight(c.ImageBaseURL, "/")
	}
	return nil
}

// window 返回滑动限频的时间窗口
func (c *config) window() time.Duration {
	return time.Duration(c.QueryWindowSeconds) * time.Second
}
