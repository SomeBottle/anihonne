package main

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"

	"anihonne/internal/database"
)

// annotateCLIArgs 构造调用 catalog annotate 的参数
// dataDir 是数据目录
// baseURL 是模型 API Base URL
// imagePath 是待标注图像路径
// subtitle 是字幕
func annotateCLIArgs(dataDir, baseURL, imagePath, subtitle string) []string {
	return []string{
		"annotate",
		"--data-dir", dataDir,
		"--model-base-url", baseURL,
		"--model-id", "test-vl",
		"--model-api-key", "test-key",
		"--model-max-retries", "0",
		"--subtitle", subtitle,
		imagePath,
	}
}

// TestAnnotateCommandSuccess 验证 annotate 读取已有标签、调用模型并以缩进 JSON 输出规范化结果
func TestAnnotateCommandSuccess(t *testing.T) {
	cfg := newTestCatalogConfig(t, "http://model.example")
	db, err := database.OpenCatalog(context.Background(), cfg.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if _, err := db.Exec(`INSERT INTO anihonne_tags(type, label, usage_count) VALUES
		('emotions', '开心', 10), ('emotions', '疲惫', 5),
		('actions', '微笑', 2), ('tones', '轻松', 1)`); err != nil {
		t.Fatal(err)
	}
	before := func() [3]int {
		var shots, tags, relations int
		if err := db.QueryRow(`SELECT COUNT(*) FROM anihonne_shots`).Scan(&shots); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM anihonne_tags`).Scan(&tags); err != nil {
			t.Fatal(err)
		}
		if err := db.QueryRow(`SELECT COUNT(*) FROM anihonne_shots_tags_rel`).Scan(&relations); err != nil {
			t.Fatal(err)
		}
		return [3]int{shots, tags, relations}
	}
	beforeCounts := before()

	imagePath := filepath.Join(cfg.DataDir, "input.jpg")
	if err := os.WriteFile(imagePath, makeTestJPEG(t, 120, 60, 180), 0o644); err != nil {
		t.Fatal(err)
	}
	rawAnnotation := `{"emotions":["开心","开心"],"actions":["微笑"],"tones":["轻松"],"objects":["桌子"],"meaning":"表达开心","intents":["庆祝"],"search_queries":["开心地笑","开心地笑"]}`
	var calls atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if r.URL.Path != "/chat/completions" || r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("模型请求路径或鉴权不正确: path=%s authorization=%q", r.URL.Path, r.Header.Get("Authorization"))
		}
		var body map[string]any
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Errorf("解析模型请求体: %v", err)
			http.Error(w, "bad request", http.StatusBadRequest)
			return
		}
		if body["model"] != "test-vl" {
			t.Errorf("model = %v", body["model"])
		}
		messages, _ := body["messages"].([]any)
		var prompt, imageURL string
		if len(messages) == 1 {
			message, _ := messages[0].(map[string]any)
			parts, _ := message["content"].([]any)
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
		}
		if !strings.Contains(prompt, "* emotions: 开心, 疲惫") ||
			!strings.Contains(prompt, "* actions: 微笑") ||
			!strings.Contains(prompt, "## subtitle\n\n测试字幕") {
			t.Errorf("提示词未包含已有标签或字幕")
		}
		if !strings.HasPrefix(imageURL, "data:image/jpeg;base64,") {
			t.Errorf("image_url 不是 JPEG data URL: %q", imageURL)
		}
		_ = json.NewEncoder(w).Encode(map[string]any{
			"choices": []any{map[string]any{
				"message":       map[string]any{"content": rawAnnotation},
				"finish_reason": "stop",
			}},
			"usage": map[string]any{
				"prompt_tokens": 120, "completion_tokens": 30, "total_tokens": 150,
			},
		})
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := runCLI(context.Background(), annotateCLIArgs(cfg.DataDir, server.URL, imagePath, "测试字幕"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("annotate 退出码 = %d，stderr=%s", code, stderr.String())
	}
	if calls.Load() != 1 {
		t.Fatalf("模型调用次数 = %d，期望 1", calls.Load())
	}
	want := annotation{
		Emotions:      []string{"开心"},
		Actions:       []string{"微笑"},
		Tones:         []string{"轻松"},
		Objects:       []string{"桌子"},
		Meaning:       "表达开心",
		Intents:       []string{"庆祝"},
		SearchQueries: []string{"开心地笑"},
	}
	wantJSON, err := json.MarshalIndent(want, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if stdout.String() != string(wantJSON)+"\n" {
		t.Fatalf("stdout 应为缩进 JSON:\n%s", stdout.String())
	}
	var got annotation
	if err := json.Unmarshal(stdout.Bytes(), &got); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("规范化结果 = %+v，期望 %+v", got, want)
	}
	if !strings.Contains(stderr.String(), "prompt_tokens=120") ||
		!strings.Contains(stderr.String(), "completion_tokens=30") {
		t.Fatalf("模型调用统计未写入 stderr: %s", stderr.String())
	}
	if after := before(); after != beforeCounts {
		t.Fatalf("annotate 不应修改数据库，调用前=%v 调用后=%v", beforeCounts, after)
	}
}

// TestAnnotateCommandRejected 验证模型拒绝时输出 REJECTED，且无数据库也能执行
func TestAnnotateCommandRejected(t *testing.T) {
	dataDir := t.TempDir()
	imagePath := filepath.Join(dataDir, "input.jpg")
	if err := os.WriteFile(imagePath, makeTestJPEG(t, 64, 36, 90), 0o644); err != nil {
		t.Fatal(err)
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		writeModelAnswer(w, "REJECTED")
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	code := runCLI(context.Background(), annotateCLIArgs(dataDir, server.URL, imagePath, "测试字幕"), &stdout, &stderr)
	if code != 0 {
		t.Fatalf("拒绝结果不应被视为命令失败: code=%d stderr=%s", code, stderr.String())
	}
	if stdout.String() != "REJECTED\n" {
		t.Fatalf("stdout = %q", stdout.String())
	}
	if _, err := os.Stat(filepath.Join(dataDir, "db", "anihonne.db")); !os.IsNotExist(err) {
		t.Fatalf("没有数据库时 annotate 不应创建数据库文件: %v", err)
	}
}

// TestAnnotateCommandErrors 验证 annotate 的参数错误、图像读取错误和图像解码错误
func TestAnnotateCommandErrors(t *testing.T) {
	dataDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	code := runCLI(context.Background(), []string{"annotate"}, &stdout, &stderr)
	if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "IMAGE_PATH") {
		t.Fatalf("缺少 IMAGE_PATH 时应返回 2 并输出用法: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runCLI(context.Background(), []string{
		"annotate",
		"--data-dir", dataDir,
		"--model-base-url", "http://127.0.0.1:1",
		"--model-id", "test-vl",
		filepath.Join(dataDir, "image.jpg"),
	}, &stdout, &stderr)
	if code != 2 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "--subtitle") {
		t.Fatalf("缺少 --subtitle 时应返回 2: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	stdout.Reset()
	stderr.Reset()
	code = runCLI(context.Background(), annotateCLIArgs(dataDir, "http://127.0.0.1:1", filepath.Join(dataDir, "missing.jpg"), "测试字幕"), &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "打开图像文件") {
		t.Fatalf("图像不存在时应返回 1: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}

	badImage := filepath.Join(dataDir, "bad.jpg")
	if err := os.WriteFile(badImage, []byte("not a jpeg"), 0o644); err != nil {
		t.Fatal(err)
	}
	stdout.Reset()
	stderr.Reset()
	code = runCLI(context.Background(), annotateCLIArgs(dataDir, "http://127.0.0.1:1", badImage, "测试字幕"), &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "预处理图像") {
		t.Fatalf("图像无法解码时应返回 1: code=%d stdout=%q stderr=%q", code, stdout.String(), stderr.String())
	}
}
