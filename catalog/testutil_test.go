package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"html"
	"image"
	"image/color"
	"image/jpeg"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

// makeTestJPEG 生成指定尺寸的纯色 JPEG，用于测试下载与原图预处理
// t 是当前测试，生成失败时直接终止
// width 和 height 是图像像素尺寸
func makeTestJPEG(t *testing.T, width, height int, shade uint8) []byte {
	t.Helper()
	canvas := image.NewRGBA(image.Rect(0, 0, width, height))
	for y := 0; y < height; y++ {
		for x := 0; x < width; x++ {
			canvas.SetRGBA(x, y, color.RGBA{R: shade, G: uint8(x * 3), B: uint8(y * 5), A: 255})
		}
	}
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, canvas, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("生成测试 JPEG: %v", err)
	}
	return buffer.Bytes()
}

// testShotID 返回一个符合 CUID v1 外观、因此带有确定上传月份的测试截图 ID
// seq 是正整数序号，必须小于一万亿，末两位用于模拟站点图片目录
func testShotID(seq int) string {
	return fmt.Sprintf("c00000001%016d", seq)
}

// fakeShot 是测试站点列表中的一条截图信息
type fakeShot struct {
	// ID 是截图唯一标识
	ID string
	// Subtitle 是原始字幕
	Subtitle string
	// OldLayout 为 true 时使用旧版图片目录和 1200 后缀
	OldLayout bool
}

// fakeAnimeShotSite 在 httptest.Server 上模拟 animeshot 列表页与图片资源
type fakeAnimeShotSite struct {
	// server 是测试 HTTP 服务
	server *httptest.Server
	// mu 保护会被测试动态修改的截图列表
	mu sync.Mutex
	// shots 是按页面展示顺序排列的截图
	shots []fakeShot
	// imageData 是所有图片请求统一返回的 JPEG 字节
	imageData []byte
	// recentRequests 统计列表页请求次数
	recentRequests atomic.Int64
	// imageRequests 统计图片下载请求次数
	imageRequests atomic.Int64
}

// newFakeAnimeShotSite 创建包含 robots.txt、列表页和图片下载路由的模拟站点
// t 是当前测试，用于注册清理回调
// shots 是列表页初始截图
// robotsBody 是 robots.txt 内容
func newFakeAnimeShotSite(t *testing.T, shots []fakeShot, robotsBody string) *fakeAnimeShotSite {
	t.Helper()
	site := &fakeAnimeShotSite{shots: append([]fakeShot(nil), shots...), imageData: makeTestJPEG(t, 64, 36, 160)}
	site.server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/robots.txt":
			_, _ = w.Write([]byte(robotsBody))
		case r.URL.Path == "/recent" || strings.HasPrefix(r.URL.Path, "/recent/"):
			site.recentRequests.Add(1)
			site.mu.Lock()
			defer site.mu.Unlock()
			var builder strings.Builder
			for _, shot := range site.shots {
				folder := shot.ID[len(shot.ID)-2:]
				imagePath := fmt.Sprintf("/uploads/%s/%s.720p.jpg", folder, shot.ID)
				if shot.OldLayout {
					imagePath = fmt.Sprintf("/uploads/legacy/%s/%s.1200.jpg", folder, shot.ID)
				}
				builder.WriteString(`<div class="card"><div class="card-image"><img src="`)
				builder.WriteString(imagePath)
				builder.WriteString(`" alt="`)
				builder.WriteString(html.EscapeString(shot.Subtitle))
				builder.WriteString(`"></div><div class="card-body"><p>fallback</p></div><div class="card-footer"><a href="/shot/`)
				builder.WriteString(shot.ID)
				builder.WriteString(`">detail</a></div></div>`)
			}
			builder.WriteString(`<div class="pagination"><a href="/recent/1">1</a></div>`)
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = w.Write([]byte(builder.String()))
		case strings.HasPrefix(r.URL.Path, "/uploads/"):
			site.imageRequests.Add(1)
			w.Header().Set("Content-Type", "image/jpeg")
			_, _ = w.Write(site.imageData)
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(site.server.Close)
	return site
}

// setShots 原子地替换测试站点的截图列表
// shots 是新的展示顺序
func (s *fakeAnimeShotSite) setShots(shots ...fakeShot) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.shots = append([]fakeShot(nil), shots...)
}

// testModelServer 创建返回预定标注结果的 OpenAI 兼容 Chat Completions 服务
// t 是当前测试
// handler 可以自定义响应逻辑；为 nil 时使用 validAnnotation 返回正常结果
func testModelServer(t *testing.T, handler func(w http.ResponseWriter, r *http.Request, body map[string]any)) *httptest.Server {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var body map[string]any
		_ = json.NewDecoder(r.Body).Decode(&body)
		if handler != nil {
			handler(w, r, body)
			return
		}
		writeModelAnswer(w, validAnnotation)
	}))
	t.Cleanup(server.Close)
	return server
}

// validAnnotation 是测试中合法的模型标注 JSON 文本
const validAnnotation = `{"emotions":["开心"],"actions":["微笑"],"tones":["轻松"],"objects":["桌子"],"meaning":"表达开心","intents":["庆祝"],"search_queries":["开心地笑"]}`

// writeModelAnswer 按 Chat Completions 格式写出一个正常候选回复
// w 是响应写入器
// content 是模型消息 content 字符串
func writeModelAnswer(w http.ResponseWriter, content string) {
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{
		"choices": []any{map[string]any{
			"message":       map[string]any{"content": content},
			"finish_reason": "stop",
		}},
	})
}

// newTestCatalogConfig 返回直接指向临时目录与模型服务的 catalog 配置
// t 是当前测试
// modelBaseURL 是模型 API 根地址
func newTestCatalogConfig(t *testing.T, modelBaseURL string) *config {
	t.Helper()
	dataDir := t.TempDir()
	return &config{
		DataDir:      dataDir,
		DBFile:       filepath.Join(dataDir, "db", "anihonne.db"),
		ShotsStorage: "local",
		Model: modelOptions{
			BaseURL:              modelBaseURL,
			ModelID:              "test-vl",
			APIKey:               "test-key",
			HeadersJSON:          `{"X-Test-Header":"yes"}`,
			ExtraBodyJSON:        `{"top_p":0.9}`,
			TimeoutSeconds:       5,
			MaxRetries:           0,
			Concurrency:          2,
			ImageShortSide:       40,
			ImageQuality:         80,
			PromptMaxTagsPerType: 20,
		},
	}
}
