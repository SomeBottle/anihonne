package database

import (
	"context"
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
)

// openTestCatalog 为单个测试打开并清理一个临时 catalog 数据库
// t 是当前测试，用于创建临时目录并在测试结束时关闭连接
func openTestCatalog(t *testing.T) *sql.DB {
	t.Helper()
	db, err := OpenCatalog(context.Background(), filepath.Join(t.TempDir(), "db", "test.db"))
	if err != nil {
		t.Fatalf("OpenCatalog: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// TestJiebaDictionaryConfigured 验证 OpenSearch 已释放内嵌词典并可通过 jieba_query 生成词级短语
func TestJiebaDictionaryConfigured(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "jieba.db")
	catalog, err := OpenCatalog(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	if err := catalog.Close(); err != nil {
		t.Fatal(err)
	}
	db, err := OpenSearch(ctx, path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var expression string
	if err := db.QueryRow("SELECT jieba_query(?)", "开心").Scan(&expression); err != nil {
		t.Fatalf("jieba_query: %v", err)
	}
	if !strings.Contains(expression, `"开心"`) {
		t.Fatalf("jieba_query 应生成词级短语约束，得到 %q", expression)
	}
	if err := WarmupJieba(ctx, db); err != nil {
		t.Fatalf("WarmupJieba: %v", err)
	}
}

// seedShot 插入一条截图、两类全文索引和一条标签关联，返回截图主键
// t 是当前测试
// db 是已经初始化的测试数据库
func seedShot(t *testing.T, db *sql.DB) int64 {
	t.Helper()
	ctx := context.Background()
	result, err := db.ExecContext(ctx, `INSERT INTO anihonne_shots
		(image_id, image_path, subtitle, annotations, image_url)
		VALUES ('c000000001', 'pictures/2024/1/test.jpg', '你好世界', '{"emotions":["开心"]}', 'https://img.test/a.jpg')`)
	if err != nil {
		t.Fatalf("insert shot: %v", err)
	}
	shotID, err := result.LastInsertId()
	if err != nil {
		t.Fatalf("LastInsertId: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO anihonne_shots_fts
		(rowid, subtitle, emotions, actions, tones, objects, meaning, intents, search_queries)
		VALUES (?, '你好世界', '开心', '', '', '', '表达开心', '', '')`, shotID); err != nil {
		t.Fatalf("insert main fts: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO anihonne_shots_pinyin_fts (rowid, subtitle) VALUES (?, '你好世界')`, shotID); err != nil {
		t.Fatalf("insert pinyin fts: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO anihonne_tags (type, label) VALUES ('emotions', '开心')`); err != nil {
		t.Fatalf("insert tag: %v", err)
	}
	if _, err := db.ExecContext(ctx, `INSERT INTO anihonne_shots_tags_rel (shot_id, tag_id)
		SELECT ?, id FROM anihonne_tags WHERE type = 'emotions' AND label = '开心'`, shotID); err != nil {
		t.Fatalf("insert relation: %v", err)
	}
	return shotID
}

// TestOpenCatalogAndSimpleSearch 验证建表、simple 查询、主索引与拼音索引都能工作
func TestOpenCatalogAndSimpleSearch(t *testing.T) {
	db := openTestCatalog(t)
	ctx := context.Background()
	shotID := seedShot(t, db)

	for _, tc := range []struct {
		name  string
		table string
		query string
	}{
		{"主索引汉字", "anihonne_shots_fts", "你好"},
		{"拼音索引全拼", "anihonne_shots_pinyin_fts", "nihaoshijie"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var got int64
			query := `SELECT rowid FROM ` + tc.table + ` WHERE ` + tc.table + ` MATCH simple_query(?)`
			if err := db.QueryRowContext(ctx, query, tc.query).Scan(&got); err != nil {
				t.Fatalf("FTS 查询失败: %v", err)
			}
			if got != shotID {
				t.Fatalf("命中 rowid = %d，期望 %d", got, shotID)
			}
		})
	}
	var empty sql.NullString
	if err := db.QueryRowContext(ctx, "SELECT simple_query(?)", "   ").Scan(&empty); err != nil {
		t.Fatalf("空查询表达式不应报错: %v", err)
	}
	if empty.String != "" {
		t.Fatalf("空白输入应得到空表达式，得到 %q", empty.String)
	}
}

// TestSearchConnectionIsReadOnly 验证 OpenSearch 建立的连接不能写入且能读取同一数据库
func TestSearchConnectionIsReadOnly(t *testing.T) {
	path := filepath.Join(t.TempDir(), "shared.db")
	catalog, err := OpenCatalog(context.Background(), path)
	if err != nil {
		t.Fatal(err)
	}
	seedShot(t, catalog)
	if err := catalog.Close(); err != nil {
		t.Fatal(err)
	}
	search, err := OpenSearch(context.Background(), path)
	if err != nil {
		t.Fatalf("OpenSearch: %v", err)
	}
	defer search.Close()
	var count int
	if err := search.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil {
		t.Fatalf("只读查询失败: %v", err)
	}
	if count != 1 {
		t.Fatalf("截图数量 = %d，期望 1", count)
	}
	var journalMode string
	if err := search.QueryRow("PRAGMA journal_mode").Scan(&journalMode); err != nil {
		t.Fatal(err)
	}
	if journalMode != "wal" {
		t.Fatalf("journal_mode = %q，期望 wal", journalMode)
	}
	var queryOnly int
	if err := search.QueryRow("PRAGMA query_only").Scan(&queryOnly); err != nil {
		t.Fatal(err)
	}
	if queryOnly != 1 {
		t.Fatalf("query_only = %d，期望 1", queryOnly)
	}
	var foreignKeys int
	if err := search.QueryRow("PRAGMA foreign_keys").Scan(&foreignKeys); err != nil {
		t.Fatal(err)
	}
	if foreignKeys != 1 {
		t.Fatalf("foreign_keys = %d，期望 1", foreignKeys)
	}
	if _, err := search.Exec("DELETE FROM anihonne_shots"); err == nil {
		t.Fatal("只读连接不应允许删除数据")
	}
}

// TestTagUsageTriggersAndCascade 验证标签计数触发器与删除截图时的关联级联
func TestTagUsageTriggersAndCascade(t *testing.T) {
	db := openTestCatalog(t)
	shotID := seedShot(t, db)
	var usage int
	if err := db.QueryRow("SELECT usage_count FROM anihonne_tags WHERE label = '开心'").Scan(&usage); err != nil {
		t.Fatal(err)
	}
	if usage != 1 {
		t.Fatalf("新增关联后 usage_count = %d，期望 1", usage)
	}
	if _, err := db.Exec("DELETE FROM anihonne_shots WHERE id = ?", shotID); err != nil {
		t.Fatalf("删除截图: %v", err)
	}
	var relations int
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots_tags_rel").Scan(&relations); err != nil {
		t.Fatal(err)
	}
	if relations != 0 {
		t.Fatalf("级联删除后关联数 = %d，期望 0", relations)
	}
	if err := db.QueryRow("SELECT usage_count FROM anihonne_tags WHERE label = '开心'").Scan(&usage); err != nil {
		t.Fatal(err)
	}
	if usage != 0 {
		t.Fatalf("删除关联后 usage_count = %d，期望 0", usage)
	}
}
