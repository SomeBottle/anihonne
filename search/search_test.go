package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"

	"anihonne/internal/database"
)

// searchFixture 持有 SQLite 读写连接、只读查询连接和待测 HTTP 处理器
type searchFixture struct {
	// cfg 是已经完成校验的服务配置
	cfg *config
	// writer 用于测试准备阶段写入数据
	writer *sql.DB
	// reader 是 API 使用的只读连接池
	reader *sql.DB
	// handler 是待测 HTTP 处理器
	handler http.Handler
}

// seedSearchShot 是一张待写入测试数据库的截图，仅包含查询相关字段
type seedSearchShot struct {
	// imageID 是截图唯一标识
	imageID string
	// imagePath 是相对图像路径
	imagePath string
	// imageURL 是原始图像地址，空字符串会写成 NULL
	imageURL string
	// subtitle 是原始字幕
	subtitle string
	// createdAt 是手工指定的创建时间，便于测试排序
	createdAt int64
	// emotions、actions、tones、objects 是四个标签列表
	emotions []string
	actions  []string
	tones    []string
	objects  []string
	// meaning、intents、search_queries 是三维语义索引文本
	meaning       string
	intents       []string
	searchQueries []string
}

// newSearchFixture 在临时数据库上初始化一组独立的 search 服务对象
// t 是当前测试，用于注册数据库关闭回调
// mutate 可以修改默认配置；为 nil 时使用默认配置
func newSearchFixture(t *testing.T, mutate func(*config)) *searchFixture {
	t.Helper()
	dataDir := t.TempDir()
	dbPath := filepath.Join(dataDir, "db", "anihonne.db")
	cfg := &config{
		ListenAddr:           ":0",
		DataDir:              dataDir,
		DBFile:               dbPath,
		QueryPaginationLimit: 10,
		TagsPaginationLimit:  100,
		QueryWindowSeconds:   60,
		QueryRateLimit:       1000,
	}
	if mutate != nil {
		mutate(cfg)
	}
	if err := cfg.finalize(); err != nil {
		t.Fatalf("配置校验失败: %v", err)
	}
	writer, err := database.OpenCatalog(context.Background(), cfg.DBFile)
	if err != nil {
		t.Fatalf("打开测试数据库: %v", err)
	}
	t.Cleanup(func() { _ = writer.Close() })
	reader, err := database.OpenSearch(context.Background(), cfg.DBFile)
	if err != nil {
		t.Fatalf("打开只读测试连接: %v", err)
	}
	t.Cleanup(func() { _ = reader.Close() })
	return &searchFixture{cfg: cfg, writer: writer, reader: reader, handler: newAPI(cfg, reader)}
}

// insertSearchShot 写入测试截图、两条全文索引和全部标签关联
// t 是当前测试
// db 是 fixture.writer
// shot 是待写入的数据
// 返回新截图的主键
func insertSearchShot(t *testing.T, db *sql.DB, shot seedSearchShot) int64 {
	t.Helper()
	var imageURL any
	if shot.imageURL != "" {
		imageURL = shot.imageURL
	}
	result, err := db.Exec(`INSERT INTO anihonne_shots
		(image_id, image_path, subtitle, annotations, image_url, created_at)
		VALUES (?, ?, ?, '{}', ?, ?)`,
		shot.imageID, shot.imagePath, shot.subtitle, imageURL, shot.createdAt)
	if err != nil {
		t.Fatalf("插入测试截图 %s: %v", shot.imageID, err)
	}
	shotID, err := result.LastInsertId()
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`INSERT INTO anihonne_shots_fts
		(rowid, subtitle, emotions, actions, tones, objects, meaning, intents, search_queries)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		shotID, shot.subtitle, strings.Join(shot.emotions, " | "), strings.Join(shot.actions, " | "),
		strings.Join(shot.tones, " | "), strings.Join(shot.objects, " | "), shot.meaning,
		strings.Join(shot.intents, " | "), strings.Join(shot.searchQueries, " | ")); err != nil {
		t.Fatalf("插入测试主索引 %s: %v", shot.imageID, err)
	}
	if _, err := db.Exec(`INSERT INTO anihonne_shots_pinyin_fts (rowid, subtitle) VALUES (?, ?)`, shotID, shot.subtitle); err != nil {
		t.Fatalf("插入测试拼音索引 %s: %v", shot.imageID, err)
	}
	groups := []struct {
		kind   string
		labels []string
	}{
		{"emotions", shot.emotions}, {"actions", shot.actions},
		{"tones", shot.tones}, {"objects", shot.objects},
	}
	for _, group := range groups {
		for _, label := range group.labels {
			if _, err := db.Exec(`INSERT OR IGNORE INTO anihonne_tags (type, label) VALUES (?, ?)`, group.kind, label); err != nil {
				t.Fatal(err)
			}
			if _, err := db.Exec(`INSERT OR IGNORE INTO anihonne_shots_tags_rel (shot_id, tag_id)
				SELECT ?, id FROM anihonne_tags WHERE type = ? AND label = ?`, shotID, group.kind, label); err != nil {
				t.Fatal(err)
			}
		}
	}
	return shotID
}

// tagIDFor 按类型和标签文本查询测试数据库中的标签主键
// t 是当前测试
// db 是 fixture.writer
// kind 和 label 唯一确定一个标签
func tagIDFor(t *testing.T, db *sql.DB, kind, label string) int64 {
	t.Helper()
	var id int64
	if err := db.QueryRow("SELECT id FROM anihonne_tags WHERE type = ? AND label = ?", kind, label).Scan(&id); err != nil {
		t.Fatalf("查询标签 %s/%s: %v", kind, label, err)
	}
	return id
}

// doJSONRequest 直接调用 HTTP 处理器并返回状态码、响应头和响应体
// t 是当前测试
// handler 是待测处理器
// method、target、body 和 remoteAddr 用于构造请求
func doJSONRequest(t *testing.T, handler http.Handler, method, target, body, remoteAddr string) *httptest.ResponseRecorder {
	t.Helper()
	request := httptest.NewRequest(method, target, strings.NewReader(body))
	if body != "" {
		request.Header.Set("Content-Type", "application/json")
	}
	if remoteAddr != "" {
		request.RemoteAddr = remoteAddr
	}
	recorder := httptest.NewRecorder()
	handler.ServeHTTP(recorder, request)
	return recorder
}

// decodeQueryResponse 解析查询接口成功响应为强类型结构
// t 是当前测试
// recorder 是处理器返回的响应
func decodeQueryResponse(t *testing.T, recorder *httptest.ResponseRecorder) (string, queryData) {
	t.Helper()
	var response struct {
		Msg  string    `json:"msg"`
		Data queryData `json:"data"`
	}
	decodeBody(t, recorder, &response)
	return response.Msg, response.Data
}

// decodeTagsResponse 解析标签接口成功响应为强类型结构
// t 是当前测试
// recorder 是处理器返回的响应
func decodeTagsResponse(t *testing.T, recorder *httptest.ResponseRecorder) (string, tagsData) {
	t.Helper()
	var response struct {
		Msg  string   `json:"msg"`
		Data tagsData `json:"data"`
	}
	decodeBody(t, recorder, &response)
	return response.Msg, response.Data
}

// decodeBody 将 HTTP 响应体解码为指定类型
// t 是当前测试
// recorder 是处理器返回的响应
// target 是解码目标
func decodeBody(t *testing.T, recorder *httptest.ResponseRecorder, target any) {
	t.Helper()
	raw, _ := io.ReadAll(recorder.Body)
	if err := json.Unmarshal(raw, target); err != nil {
		t.Fatalf("响应不是预期 JSON: %v; body=%s", err, raw)
	}
}

// assertErrorEnvelope 验证失败响应具有指定状态码、空对象 data 和合法 JSON
// t 是当前测试
// recorder 是处理器返回的响应
// status 是期望 HTTP 状态码
func assertErrorEnvelope(t *testing.T, recorder *httptest.ResponseRecorder, status int) {
	t.Helper()
	if recorder.Code != status {
		t.Fatalf("状态码 = %d，期望 %d; body=%s", recorder.Code, status, recorder.Body.Bytes())
	}
	if got := recorder.Header().Get("Content-Type"); got != "application/json; charset=utf-8" {
		t.Fatalf("Content-Type = %q", got)
	}
	var envelope struct {
		Msg  string                     `json:"msg"`
		Data map[string]json.RawMessage `json:"data"`
	}
	decodeBody(t, recorder, &envelope)
	if envelope.Msg == "" {
		t.Fatal("错误响应的 msg 不能为空")
	}
	if envelope.Data == nil || len(envelope.Data) != 0 {
		t.Fatalf("错误响应的 data 应为空对象，得到 %#v", envelope.Data)
	}
}

// queryJSON 生成查询请求体，省去测试中反复拼接 JSON 的样板代码
// t 是当前测试
// value 是会被序列化的任意请求结构
func queryJSON(t *testing.T, value any) string {
	t.Helper()
	encoded, err := json.Marshal(value)
	if err != nil {
		t.Fatalf("序列化查询请求: %v", err)
	}
	return string(encoded)
}

// requireNextQueryCursor 断言查询结果还有下一页并返回响应中的游标
// t 是当前测试
// data 是 /v1/query 的成功响应数据
func requireNextQueryCursor(t *testing.T, data queryData) string {
	t.Helper()
	if !data.Pagination.HasMore || data.Pagination.Cursor == nil || *data.Pagination.Cursor == "" {
		t.Fatalf("应还有下一页和 cursor，pagination=%+v", data.Pagination)
	}
	return *data.Pagination.Cursor
}

// requireNextTagCursor 断言标签结果还有下一页并返回响应中的游标
// t 是当前测试
// data 是 /v1/tags 的成功响应数据
func requireNextTagCursor(t *testing.T, data tagsData) string {
	t.Helper()
	if !data.Pagination.HasMore || data.Pagination.Cursor == nil || *data.Pagination.Cursor == "" {
		t.Fatalf("应还有下一页和 cursor，pagination=%+v", data.Pagination)
	}
	return *data.Pagination.Cursor
}
