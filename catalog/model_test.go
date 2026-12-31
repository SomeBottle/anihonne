package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"anihonne/internal/database"
)

// openModelTestDB 为模型与标注测试打开一个临时 catalog 数据库
// t 是当前测试
func openModelTestDB(t *testing.T) *sql.DB {
	t.Helper()
	db, err := database.OpenCatalog(context.Background(), filepath.Join(t.TempDir(), "db", "model.db"))
	if err != nil {
		t.Fatalf("OpenCatalog: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	return db
}

// chatResponse 构造一条 Chat Completions 成功响应
// t 是当前测试
// content 是 message.content 的原始 JSON 表示
// finishReason 是 choice.finish_reason
func chatResponse(t *testing.T, content any, finishReason string) []byte {
	t.Helper()
	payload := map[string]any{
		"choices": []any{map[string]any{
			"message":       map[string]any{"content": content},
			"finish_reason": finishReason,
		}},
	}
	encoded, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	return encoded
}

// TestParseModelResponse 覆盖字符串、内容数组、直接对象、拒绝、错误响应与约束校验
func TestParseModelResponse(t *testing.T) {
	withDuplicates := `{"emotions":["開心","开心"],"actions":[],"tones":[],"objects":["DVD碟盒"],"meaning":"开心","intents":[],"search_queries":[]}`
	decision, err := parseModelResponse(chatResponse(t, withDuplicates, "stop"))
	if err != nil {
		t.Fatalf("合法响应解析失败: %v", err)
	}
	if decision.Rejected || decision.Raw != withDuplicates || len(decision.Normalized.Emotions) != 1 || decision.Normalized.Emotions[0] != "开心" ||
		len(decision.Normalized.Objects) != 1 || decision.Normalized.Objects[0] != "dvd碟盒" {
		t.Fatalf("合法响应结果不正确: %+v", decision)
	}
	partsDecision, err := parseModelResponse(chatResponse(t, []any{
		map[string]any{"type": "text", "text": validAnnotation},
		map[string]any{"type": "text", "text": " "},
	}, "stop"))
	if err != nil || partsDecision.Rejected || partsDecision.Raw != validAnnotation {
		t.Fatalf("内容片段数组解析失败: %+v, %v", partsDecision, err)
	}
	objectDecision, err := parseModelResponse(chatResponse(t, json.RawMessage(validAnnotation), "stop"))
	if err != nil || objectDecision.Rejected || objectDecision.Raw != validAnnotation {
		t.Fatalf("直接 JSON 对象 content 解析失败: %+v, %v", objectDecision, err)
	}
	rejected, err := parseModelResponse(chatResponse(t, "REJECTED", "stop"))
	if err != nil || !rejected.Rejected {
		t.Fatalf("REJECTED 应返回拒绝结果: %+v, %v", rejected, err)
	}
	filtered, err := parseModelResponse(chatResponse(t, "任意内容", "content_filter"))
	if err != nil || !filtered.Rejected {
		t.Fatalf("content_filter 应返回拒绝结果: %+v, %v", filtered, err)
	}
	refused, err := parseModelResponse([]byte(`{"choices":[{"message":{"content":null,"refusal":"不能处理"},"finish_reason":"stop"}]}`))
	if err != nil || !refused.Rejected {
		t.Fatalf("refusal 应返回拒绝结果: %+v, %v", refused, err)
	}

	badPayloads := map[string][]byte{
		"非法 JSON":       []byte(`{"choices": [`),
		"服务端错误字段":       []byte(`{"error":{"message":"upstream failed"}}`),
		"缺少候选":          []byte(`{"choices":[]}`),
		"空内容":           chatResponse(t, "   ", "stop"),
		"Markdown 包裹":   chatResponse(t, "```json\n"+validAnnotation+"\n```", "stop"),
		"JSON 后多余文本":    chatResponse(t, validAnnotation+" trailing", "stop"),
		"标签含标点":         chatResponse(t, `{"emotions":["开心 happy!"],"actions":[],"tones":[],"objects":[],"meaning":"","intents":[],"search_queries":[]}`, "stop"),
		"标签超过 6 项":      chatResponse(t, `{"emotions":["一","二","三","四","五","六","七"],"actions":[],"tones":[],"objects":[],"meaning":"","intents":[],"search_queries":[]}`, "stop"),
		"meaning 超过 50": chatResponse(t, `{"emotions":[],"actions":[],"tones":[],"objects":[],"meaning":"`+strings.Repeat("字", 51)+`","intents":[],"search_queries":[]}`, "stop"),
		"搜索语句超过 5 条":    chatResponse(t, `{"emotions":[],"actions":[],"tones":[],"objects":[],"meaning":"","intents":[],"search_queries":["1","2","3","4","5","6"]}`, "stop"),
	}
	for name, payload := range badPayloads {
		if _, err := parseModelResponse(payload); err == nil {
			t.Errorf("%s 应返回错误", name)
		}
	}
}

// TestModelAnnotatePromptHeadersAndRetry 验证提示词动态标签、附加请求头/请求体以及瞬时 500 的重试
func TestModelAnnotatePromptHeadersAndRetry(t *testing.T) {
	db := openModelTestDB(t)
	if _, err := db.Exec(`INSERT INTO anihonne_tags(type,label,usage_count) VALUES
		('emotions','疲惫',5),('emotions','开心',10),('emotions','零使用',0),('actions','微笑',2)`); err != nil {
		t.Fatal(err)
	}
	var calls atomic.Int64
	var bodyChecked atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		call := calls.Add(1)
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("解析模型请求体: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if call == 1 {
			http.Error(w, `{"error":{"message":"temporary"}}`, http.StatusInternalServerError)
			return
		}
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" ||
			r.Header.Get("X-Test-Header") != "yes" || r.Header.Get("Content-Type") != "application/json" {
			t.Errorf("模型请求头或路径不正确: path=%s headers=%v", r.URL.Path, r.Header)
		}
		if body["model"] != "test-vl" || body["top_p"] != 0.9 || body["temperature"] != 0.25 || body["max_tokens"] != float64(321) {
			t.Errorf("模型请求体缺少预期参数: model=%v top_p=%v temperature=%v max_tokens=%v", body["model"], body["top_p"], body["temperature"], body["max_tokens"])
		}
		messages, _ := body["messages"].([]any)
		if len(messages) != 1 {
			t.Errorf("messages 数量 = %d", len(messages))
			http.Error(w, "bad", http.StatusBadRequest)
			return
		}
		message, _ := messages[0].(map[string]any)
		parts, _ := message["content"].([]any)
		prompt, imageURL := "", ""
		for _, rawPart := range parts {
			part, _ := rawPart.(map[string]any)
			if part["type"] == "text" {
				prompt, _ = part["text"].(string)
			}
			if part["type"] == "image_url" {
				imagePart, _ := part["image_url"].(map[string]any)
				imageURL, _ = imagePart["url"].(string)
			}
		}
		emotionIndex := strings.Index(prompt, "* emotions: 开心, 疲惫")
		actionIndex := strings.Index(prompt, "* actions: 微笑")
		subtitleIndex := strings.Index(prompt, "## subtitle\n\n这一次的字幕")
		if emotionIndex < 0 || actionIndex < 0 || subtitleIndex < 0 || emotionIndex > subtitleIndex || actionIndex > subtitleIndex {
			t.Errorf("提示词未包含有序标签或字幕: emotions=%d actions=%d subtitle=%d\n%s", emotionIndex, actionIndex, subtitleIndex, prompt)
		}
		if strings.Contains(prompt, "零使用") {
			t.Errorf("使用次数为 0 的旧标签不应进入提示词")
		}
		if !strings.HasPrefix(imageURL, "data:image/jpeg;base64,") {
			t.Errorf("image_url 不是 JPEG data URL: %q", imageURL)
		}
		bodyChecked.Store(true)
		writeModelAnswer(w, validAnnotation)
	}))
	defer server.Close()
	cfg := newTestCatalogConfig(t, server.URL)
	cfg.Model.MaxRetries = 1
	cfg.Model.Temperature = optionalFloat{value: 0.25, set: true}
	cfg.Model.MaxOutputTokens = optionalInt{value: 321, set: true}
	client, err := newModelClient(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	decision, err := client.annotate(context.Background(), []byte("fake-jpeg-bytes"), "这一次的字幕")
	if err != nil {
		t.Fatalf("annotate: %v", err)
	}
	if decision.Rejected || decision.Normalized.Meaning != "表达开心" {
		t.Fatalf("标注结果不正确: %+v", decision)
	}
	if calls.Load() != 2 || !bodyChecked.Load() {
		t.Fatalf("calls=%d bodyChecked=%v", calls.Load(), bodyChecked.Load())
	}
	if time.Since(start) < 400*time.Millisecond {
		t.Logf("重试间隔较短: %s", time.Since(start))
	}
	// 字幕里自带的占位符不能被二次展开，确保最后一次替换才处理 subtitle
	prompt, err := client.buildPrompt(context.Background(), "字幕里有 {{emotions_tags}} 和 {{subtitle}}")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(prompt, "字幕里有 {{emotions_tags}} 和 {{subtitle}}") {
		t.Fatal("字幕中的占位符文本被错误替换")
	}
}

// TestModelAnnotateContentPolicyReject 验证内容审核 400 被识别为 REJECTED 且不会重试
func TestModelAnnotateContentPolicyReject(t *testing.T) {
	db := openModelTestDB(t)
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"content_policy_violation","message":"blocked"}}`))
	}))
	defer server.Close()
	cfg := newTestCatalogConfig(t, server.URL)
	cfg.Model.MaxRetries = 2
	client, err := newModelClient(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	decision, err := client.annotate(context.Background(), []byte("fake"), "字幕")
	if err != nil || !decision.Rejected {
		t.Fatalf("内容审核拒绝结果不正确: %+v, %v", decision, err)
	}
	if calls.Load() != 1 {
		t.Fatalf("内容审核拒绝不应重试，调用次数 = %d", calls.Load())
	}
}

// TestModelAnnotateRetriesInvalidOutput 验证不满足提示词约束的成功响应会重试，重试耗尽后返回错误
func TestModelAnnotateRetriesInvalidOutput(t *testing.T) {
	db := openModelTestDB(t)
	var calls atomic.Int64
	invalid := `{"emotions":["开心 happy!"],"actions":[],"tones":[],"objects":[],"meaning":"","intents":[],"search_queries":[]}`
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		writeModelAnswer(w, invalid)
	}))
	defer server.Close()
	cfg := newTestCatalogConfig(t, server.URL)
	cfg.Model.MaxRetries = 1
	client, err := newModelClient(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.annotate(context.Background(), []byte("fake"), "字幕"); err == nil {
		t.Fatal("持续返回非法标注时应返回错误")
	}
	if calls.Load() != 2 {
		t.Fatalf("首次请求加一次重试应为 2 次，实际 %d", calls.Load())
	}
}

// TestModelRequestDelaySpacing 验证连续两次模型请求之间会按配置等待随机间隔
func TestModelRequestDelaySpacing(t *testing.T) {
	db := openModelTestDB(t)
	arrivals := make(chan time.Time, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		arrivals <- time.Now()
		writeModelAnswer(w, validAnnotation)
	}))
	defer server.Close()
	cfg := newTestCatalogConfig(t, server.URL)
	cfg.Model.RequestDelayMin = 0.05
	cfg.Model.RequestDelayMax = 0.05
	client, err := newModelClient(cfg, db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := client.annotate(context.Background(), []byte("fake"), "字幕"); err != nil {
		t.Fatal(err)
	}
	if _, err := client.annotate(context.Background(), []byte("fake"), "字幕"); err != nil {
		t.Fatal(err)
	}
	first := <-arrivals
	second := <-arrivals
	if gap := second.Sub(first); gap < 35*time.Millisecond {
		t.Fatalf("相邻模型请求间隔 = %s，未应用约 50ms 的配置延迟", gap)
	}
}
