// Package database 负责 AniHonne 的 SQLite 初始化、simple 扩展加载和连接配置
package database

import (
	"bytes"
	"context"
	"database/sql"
	"embed"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"

	"github.com/mattn/go-sqlite3"
)

// schemaSQL 保存建表、建索引和触发器语句，初始化时可以重复执行
//
//go:embed schema.sql
var schemaSQL string

// extensionFiles 内嵌已发布的 simple 动态库和 jieba 词典，避免部署时还要额外安装资源文件
//
//go:embed libsimple
var extensionFiles embed.FS

const (
	// driverName 是本包向 database/sql 注册的专用驱动名
	driverName = "anihonne_sqlite3"
	// simpleExtensionVersion 参与缓存目录命名，替换内嵌扩展时同步修改
	simpleExtensionVersion = "0.7.1"
)

var (
	// driverOnce 保证动态库只释放到磁盘一次，并且只注册一次驱动
	driverOnce sync.Once
	// driverErr 保存初始化驱动时发生的错误，供后续调用重复返回
	driverErr error
	// dictOnce 保证内嵌 jieba 词典只释放到缓存目录一次
	dictOnce sync.Once
	// dictErr 保存释放 jieba 词典时发生的错误
	dictErr error
	// dictDir 是释放后可交给 jieba_dict() 的词典目录
	dictDir string
)

// OpenCatalog 打开供 catalog 写入的数据库，并确保表、索引和触发器已经存在
// ctx 用于控制建表和验证语句的执行期限
// path 是 SQLite 数据库文件路径，不存在时会被创建
func OpenCatalog(ctx context.Context, path string) (*sql.DB, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return nil, fmt.Errorf("创建数据库目录: %w", err)
	}
	db, err := open(ctx, path, false, 1)
	if err != nil {
		return nil, err
	}
	if _, err := db.ExecContext(ctx, schemaSQL); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("初始化数据库结构: %w", err)
	}
	if err := verify(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// OpenSearch 以只读方式打开已有的数据库，供 search 服务并发查询
// ctx 用于控制结构校验语句的执行期限
// path 是 SQLite 数据库文件路径，文件不存在时返回错误
func OpenSearch(ctx context.Context, path string) (*sql.DB, error) {
	info, err := os.Stat(path)
	if err != nil {
		return nil, fmt.Errorf("打开数据库文件: %w", err)
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("数据库路径不是普通文件: %s", path)
	}
	db, err := open(ctx, path, true, 8)
	if err != nil {
		return nil, err
	}
	if err := verify(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := configureJieba(ctx, db); err != nil {
		_ = db.Close()
		return nil, err
	}
	return db, nil
}

// open 按读写或只读场景构造 DSN 并创建连接池
// ctx 用于控制打开连接时的校验查询
// path 是数据库文件路径
// queryOnly 为 true 时每个连接都执行 query_only，防止查询服务误写数据
// maxConns 是连接池允许打开的最大连接数
func open(ctx context.Context, path string, queryOnly bool, maxConns int) (*sql.DB, error) {
	name, err := ensureDriver()
	if err != nil {
		return nil, err
	}
	params := url.Values{}
	params.Set("_busy_timeout", "5000")
	params.Set("_foreign_keys", "on")
	params.Set("_journal_mode", "WAL")
	params.Set("_synchronous", "NORMAL")
	if queryOnly {
		params.Set("_query_only", "on")
	} else {
		// 先在获取写锁后查询待删条目，防止与其他 catalog 进程的写入交错
		params.Set("_txlock", "immediate")
	}
	db, err := sql.Open(name, path+"?"+params.Encode())
	if err != nil {
		return nil, fmt.Errorf("打开数据库: %w", err)
	}
	db.SetMaxOpenConns(maxConns)
	db.SetMaxIdleConns(maxConns)
	if err := db.PingContext(ctx); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("连接数据库: %w", err)
	}
	return db, nil
}

// verify 检查 schema 和 simple 扩展是否都可用，避免到查询时才暴露配置问题
// ctx 用于控制校验 SQL 的执行期限
// db 是已经打开的数据库连接
func verify(ctx context.Context, db *sql.DB) error {
	var query string
	if err := db.QueryRowContext(ctx, "SELECT simple_query('测试')").Scan(&query); err != nil {
		return fmt.Errorf("加载 simple 全文检索扩展: %w", err)
	}
	var count int
	const check = `SELECT COUNT(*) FROM sqlite_master WHERE name IN (
		'anihonne_shots', 'anihonne_shots_fts', 'anihonne_shots_pinyin_fts',
		'anihonne_tags', 'anihonne_shots_tags_rel')`
	if err := db.QueryRowContext(ctx, check).Scan(&count); err != nil {
		return fmt.Errorf("校验数据库结构: %w", err)
	}
	if count != 5 {
		return errors.New("数据库尚未初始化，请先运行 catalog 命令")
	}
	return nil
}

// ensureDriver 准备 simple 动态库并注册携带扩展的 sqlite3 驱动
func ensureDriver() (string, error) {
	driverOnce.Do(func() {
		path, err := extensionPath()
		if err != nil {
			driverErr = err
			return
		}
		sql.Register(driverName, &sqlite3.SQLiteDriver{Extensions: []string{path}})
	})
	if driverErr != nil {
		return "", driverErr
	}
	return driverName, nil
}

// WarmupJieba 先触发一次 jieba_query，让词典加载发生在服务开始接收请求之前
// ctx 用于控制预热查询的执行期限
// db 必须通过 OpenSearch 打开，此时 jieba_dict 已经配置
func WarmupJieba(ctx context.Context, db *sql.DB) error {
	var expression sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT jieba_query(?)", "预热").Scan(&expression); err != nil {
		return fmt.Errorf("预热 jieba 分词: %w", err)
	}
	return nil
}

// configureJieba 把内嵌词典释放到缓存目录，并在当前数据库连接上设置 jieba_dict
// ctx 用于控制配置 SQL 的执行期限
// db 是已经加载 simple 扩展的数据库连接
func configureJieba(ctx context.Context, db *sql.DB) error {
	dir, err := jiebaDictDir()
	if err != nil {
		return err
	}
	var configured sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT jieba_dict(?)", dir).Scan(&configured); err != nil {
		return fmt.Errorf("配置 jieba 词典: %w", err)
	}
	return nil
}

// jiebaDictDir 惰性释放内嵌的 jieba 词典目录，保证 jieba_query 可以找到全部词典文件
func jiebaDictDir() (string, error) {
	dictOnce.Do(func() {
		root, err := cacheRootDir()
		if err != nil {
			dictErr = err
			return
		}
		target := filepath.Join(root, "dict")
		err = fs.WalkDir(extensionFiles, "libsimple/dict", func(walkPath string, entry fs.DirEntry, walkErr error) error {
			if walkErr != nil {
				return walkErr
			}
			relative := strings.TrimPrefix(walkPath, "libsimple/dict")
			relative = strings.TrimPrefix(relative, "/")
			destination := target
			if relative != "" {
				destination = filepath.Join(target, filepath.FromSlash(relative))
			}
			if entry.IsDir() {
				return os.MkdirAll(destination, 0o700)
			}
			data, err := extensionFiles.ReadFile(walkPath)
			if err != nil {
				return err
			}
			return writeAssetIfChanged(destination, data, 0o600)
		})
		if err != nil {
			dictErr = fmt.Errorf("释放 jieba 词典: %w", err)
			return
		}
		dictDir = target
	})
	if dictErr != nil {
		return "", dictErr
	}
	return dictDir, nil
}

// extensionPath 优先使用显式配置的扩展文件，否则释放与当前平台匹配的内嵌动态库
func extensionPath() (string, error) {
	if configured := os.Getenv("ANIHONNE_SIMPLE_EXTENSION"); configured != "" {
		path, err := filepath.Abs(configured)
		if err != nil {
			return "", fmt.Errorf("解析 ANIHONNE_SIMPLE_EXTENSION: %w", err)
		}
		if _, err := os.Stat(path); err != nil {
			return "", fmt.Errorf("读取 ANIHONNE_SIMPLE_EXTENSION: %w", err)
		}
		return path, nil
	}

	var embedded string
	switch {
	case runtime.GOOS == "windows" && runtime.GOARCH == "amd64":
		embedded = "libsimple/simple.dll"
	case runtime.GOOS == "linux" && runtime.GOARCH == "amd64":
		embedded = "libsimple/libsimple.so"
	default:
		return "", fmt.Errorf("当前平台 %s/%s 没有内嵌 simple 扩展，请通过 ANIHONNE_SIMPLE_EXTENSION 指定动态库", runtime.GOOS, runtime.GOARCH)
	}
	data, err := extensionFiles.ReadFile(embedded)
	if err != nil {
		return "", fmt.Errorf("读取内嵌 simple 扩展: %w", err)
	}
	root, err := cacheRootDir()
	if err != nil {
		return "", err
	}
	target := filepath.Join(root, filepath.Base(embedded))
	if err := writeAssetIfChanged(target, data, 0o700); err != nil {
		return "", fmt.Errorf("释放 simple 扩展: %w", err)
	}
	return target, nil
}

// cacheRootDir 返回存放内嵌动态库和词典的缓存目录，无法获取用户缓存目录时退化为系统临时目录
func cacheRootDir() (string, error) {
	cacheRoot, err := os.UserCacheDir()
	if err != nil || cacheRoot == "" {
		cacheRoot = os.TempDir()
	}
	dir := filepath.Join(cacheRoot, "anihonne", "simple-"+simpleExtensionVersion)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", fmt.Errorf("创建扩展缓存目录: %w", err)
	}
	return dir, nil
}

// writeAssetIfChanged 在内容不同或文件不存在时原子写入资源，内容相同则跳过重复落盘
// target 是目标文件路径
// data 是期望的文件完整内容
// perm 是目标文件权限
func writeAssetIfChanged(target string, data []byte, perm fs.FileMode) error {
	// 缓存文件可能被中断写入，因此每次都比对内容后再决定是否覆盖
	current, readErr := os.ReadFile(target)
	if readErr == nil && bytes.Equal(current, data) {
		return nil
	}
	dir := filepath.Dir(target)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("创建资源目录: %w", err)
	}
	tmp, err := os.CreateTemp(dir, ".anihonne-asset-*")
	if err != nil {
		return fmt.Errorf("创建资源临时文件: %w", err)
	}
	tmpName := tmp.Name()
	defer os.Remove(tmpName)
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("写入资源临时文件: %w", err)
	}
	if err := tmp.Chmod(perm); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("设置资源权限: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("关闭资源临时文件: %w", err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("发布资源文件: %w", err)
	}
	return nil
}
