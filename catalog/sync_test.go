package main

import (
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"anihonne/internal/database"
)

// syncTestOptions 返回不等待且只扫描指定页数的测试抓取参数
// siteURL 是模拟站点根 URL
// maxPages 是最多扫描页数，0 表示不限制
func syncTestOptions(siteURL string, maxPages int) syncOptions {
	return syncOptions{URL: siteURL, StartPage: 1, MaxPages: maxPages, DelayMin: 0, DelayMax: 0}
}

// TestSyncIndexesAndThenResumes 验证同步能下载、标注、写两类索引和图片，并保留增量边界
func TestSyncIndexesAndThenResumes(t *testing.T) {
	site := newFakeAnimeShotSite(t, []fakeShot{
		{ID: testShotID(1), Subtitle: "今天很开心"},
		{ID: testShotID(2), Subtitle: "一起笑吧"},
	}, "User-agent: *\nAllow: /\n")
	var modelCalls atomic.Int64
	var sawPrompt, sawImage, sawExtra, sawHeader atomic.Bool
	model := testModelServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		modelCalls.Add(1)
		if r.URL.Path == "/chat/completions" {
			sawHeader.Store(r.Header.Get("X-Test-Header") == "yes")
		}
		if body["model"] == "test-vl" && body["top_p"] == 0.9 {
			sawExtra.Store(true)
		}
		messages, _ := body["messages"].([]any)
		if len(messages) == 1 {
			message, _ := messages[0].(map[string]any)
			parts, _ := message["content"].([]any)
			for _, rawPart := range parts {
				part, _ := rawPart.(map[string]any)
				switch part["type"] {
				case "text":
					text, _ := part["text"].(string)
					if strings.Contains(text, "## subtitle") && strings.Contains(text, "今天很开心") {
						sawPrompt.Store(true)
					}
				case "image_url":
					imagePart, _ := part["image_url"].(map[string]any)
					url, _ := imagePart["url"].(string)
					if strings.HasPrefix(url, "data:image/jpeg;base64,") {
						sawImage.Store(true)
					}
				}
			}
		}
		writeModelAnswer(w, validAnnotation)
	})
	cfg := newTestCatalogConfig(t, model.URL)
	options := syncTestOptions(site.server.URL+"/", 1)
	if err := runSync(context.Background(), cfg, options); err != nil {
		t.Fatalf("第一次 runSync: %v", err)
	}
	if modelCalls.Load() != 2 {
		t.Fatalf("模型调用次数 = %d，期望 2", modelCalls.Load())
	}
	ids, _, err := readShotIDs(filepath.Join(cfg.DataDir, "ids.comma"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 2 {
		t.Fatalf("首次同步后 ids.comma 数量 = %d，期望 2", len(ids))
	}
	metadataData, err := os.ReadFile(filepath.Join(cfg.DataDir, "metadata", "1970", "1", "map.json"))
	if err != nil {
		t.Fatal(err)
	}
	var metadataEntries map[string]json.RawMessage
	if err := json.Unmarshal(metadataData, &metadataEntries); err != nil {
		t.Fatal(err)
	}
	if len(metadataEntries) != 2 {
		t.Fatalf("首次同步后 metadata 数量 = %d，期望 2", len(metadataEntries))
	}
	if !sawPrompt.Load() || !sawImage.Load() || !sawExtra.Load() || !sawHeader.Load() {
		t.Fatalf("模型请求内容不完整: prompt=%v image=%v extra=%v header=%v", sawPrompt.Load(), sawImage.Load(), sawExtra.Load(), sawHeader.Load())
	}
	db, err := database.OpenCatalog(context.Background(), cfg.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("截图数 = %d，期望 2", count)
	}
	var imagePath string
	var createdAt int64
	if err := db.QueryRow("SELECT image_path, created_at FROM anihonne_shots WHERE image_id = ?", testShotID(1)).Scan(&imagePath, &createdAt); err != nil {
		t.Fatal(err)
	}
	if imagePath != "pictures/1970/1/"+testShotID(1)+".1080p.jpg" {
		t.Fatalf("image_path = %q", imagePath)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, filepath.FromSlash(imagePath))); err != nil {
		t.Fatalf("保存的原图不可用: %v", err)
	}
	if createdAt <= 0 {
		t.Fatalf("created_at 应由数据库默认值填充，得到 %d", createdAt)
	}
	var pinyinHits int
	if err := db.QueryRow(`SELECT COUNT(*) FROM anihonne_shots_pinyin_fts
		WHERE anihonne_shots_pinyin_fts MATCH simple_query('jintianhenkaixin')`).Scan(&pinyinHits); err != nil {
		t.Fatalf("拼音检索失败: %v", err)
	}
	if pinyinHits != 1 {
		t.Fatalf("拼音命中数 = %d，期望 1", pinyinHits)
	}
	var tagUsage int
	if err := db.QueryRow("SELECT usage_count FROM anihonne_tags WHERE type = 'emotions' AND label = '开心'").Scan(&tagUsage); err != nil {
		t.Fatal(err)
	}
	if tagUsage != 2 {
		t.Fatalf("标签 usage_count = %d，期望 2", tagUsage)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, "db", syncStateFileName)); !os.IsNotExist(err) {
		t.Fatalf("成功同步后应清理状态文件，stat err = %v", err)
	}

	// 没有新截图时，第二次增量同步应在遇到第一条既有记录后立刻停下，不再调用模型
	if err := runSync(context.Background(), cfg, options); err != nil {
		t.Fatalf("第二次 runSync: %v", err)
	}
	if modelCalls.Load() != 2 {
		t.Fatalf("重复同步不应再次调用模型，调用次数 = %d", modelCalls.Load())
	}

	// 新截图排在最前面时，只处理它，并在下一条既有记录处停止
	site.setShots(
		fakeShot{ID: testShotID(3), Subtitle: "新的开始"},
		fakeShot{ID: testShotID(1), Subtitle: "今天很开心"},
		fakeShot{ID: testShotID(2), Subtitle: "一起笑吧"},
	)
	if err := runSync(context.Background(), cfg, options); err != nil {
		t.Fatalf("第三次 runSync: %v", err)
	}
	if modelCalls.Load() != 3 {
		t.Fatalf("新增一张截图后模型调用次数 = %d，期望 3", modelCalls.Load())
	}
	ids, _, err = readShotIDs(filepath.Join(cfg.DataDir, "ids.comma"))
	if err != nil {
		t.Fatal(err)
	}
	if len(ids) != 3 {
		t.Fatalf("新增后 ids.comma 数量 = %d，期望 3", len(ids))
	}
	metadataData, err = os.ReadFile(filepath.Join(cfg.DataDir, "metadata", "1970", "1", "map.json"))
	if err != nil {
		t.Fatal(err)
	}
	if err := json.Unmarshal(metadataData, &metadataEntries); err != nil {
		t.Fatal(err)
	}
	if len(metadataEntries) != 3 {
		t.Fatalf("新增后 metadata 数量 = %d，期望 3", len(metadataEntries))
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 3 {
		t.Fatalf("新增后截图数 = %d，期望 3", count)
	}
}

// TestSyncCanResumeAfterModelFailure 验证并发数为 1 时中断后只重试未完成条目，不重复调用已完成截图
func TestSyncCanResumeAfterModelFailure(t *testing.T) {
	site := newFakeAnimeShotSite(t, []fakeShot{
		{ID: testShotID(11), Subtitle: "第一张"},
		{ID: testShotID(12), Subtitle: "第二张"},
	}, "User-agent: *\nAllow: /\n")
	var calls atomic.Int64
	var failSecond atomic.Bool
	failSecond.Store(true)
	model := testModelServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		calls.Add(1)
		// 字幕位于提示词文本末尾，用请求体原文区分当前处理的是哪张截图
		raw, _ := json.Marshal(body)
		if failSecond.Load() && strings.Contains(string(raw), "第二张") {
			http.Error(w, `{"error":{"message":"temporary upstream failure"}}`, http.StatusInternalServerError)
			return
		}
		writeModelAnswer(w, validAnnotation)
	})
	cfg := newTestCatalogConfig(t, model.URL)
	cfg.Model.Concurrency = 1
	options := syncTestOptions(site.server.URL, 1)
	err := runSync(context.Background(), cfg, options)
	if err == nil {
		t.Fatal("第二张截图模型失败时第一次同步应返回错误")
	}
	statePath := filepath.Join(cfg.DataDir, "db", syncStateFileName)
	state, readErr := os.ReadFile(statePath)
	if readErr != nil {
		t.Fatalf("失败后应保留恢复状态: %v", readErr)
	}
	if !strings.Contains(string(state), testShotID(11)) || !strings.Contains(string(state), testShotID(12)) {
		t.Fatalf("恢复状态没有包含两张新截图: %s", state)
	}
	db, err := database.OpenCatalog(context.Background(), cfg.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("失败时已成功一张，截图数 = %d", count)
	}
	callsAfterFailure := calls.Load()
	failSecond.Store(false)
	if err := runSync(context.Background(), cfg, options); err != nil {
		t.Fatalf("恢复 runSync: %v", err)
	}
	if calls.Load() != callsAfterFailure+1 {
		t.Fatalf("恢复时应只调用一次模型处理失败条目，新增调用 = %d", calls.Load()-callsAfterFailure)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("恢复完成后截图数 = %d，期望 2", count)
	}
	if _, err := os.Stat(statePath); !os.IsNotExist(err) {
		t.Fatalf("恢复完成后应清理状态文件: %v", err)
	}
}

// TestSyncWritesMetadataAndCanBeReimported 验证 sync 写出 ids.comma 和 metadata，并能在数据库重建后被 import-legacy 导入
func TestSyncWritesMetadataAndCanBeReimported(t *testing.T) {
	firstID := testShotID(21)
	secondID := testShotID(22)
	site := newFakeAnimeShotSite(t, []fakeShot{
		{ID: firstID, Subtitle: "普通截图"},
		{ID: secondID, Subtitle: "旧版截图", Legacy: true},
	}, "User-agent: *\nAllow: /\n")
	model := testModelServer(t, nil)
	cfg := newTestCatalogConfig(t, model.URL)
	if err := runSync(context.Background(), cfg, syncTestOptions(site.server.URL, 1)); err != nil {
		t.Fatalf("runSync: %v", err)
	}

	ids, _, err := readShotIDs(filepath.Join(cfg.DataDir, "ids.comma"))
	if err != nil {
		t.Fatalf("读取 sync 写入的 ids.comma: %v", err)
	}
	_, firstExists := ids[firstID]
	_, secondExists := ids[secondID]
	if len(ids) != 2 || !firstExists || !secondExists {
		t.Fatalf("sync 写入的 ids.comma = %v", ids)
	}

	mapPath := filepath.Join(cfg.DataDir, "metadata", "1970", "1", "map.json")
	data, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatalf("读取 sync 写入的 metadata: %v", err)
	}
	var entries map[string]shotMetadata
	if err := json.Unmarshal(data, &entries); err != nil {
		t.Fatalf("解析 sync 写入的 metadata: %v", err)
	}
	normalName := firstID + ".1080p.jpg"
	legacyName := secondID + ".1200.jpg"
	if len(entries) != 2 {
		t.Fatalf("metadata 条目数 = %d，期望 2", len(entries))
	}
	if entry := entries[normalName]; entry.ID != firstID || entry.Subtitle != "普通截图" ||
		entry.UploadedAt != "1970-01-01T00:00:00.001Z" || entry.Resolution != "1080p" ||
		entry.DetailURL != site.server.URL+"/shot/"+firstID ||
		entry.ImageURL != site.server.URL+"/uploads/"+firstID[len(firstID)-2:]+"/"+normalName {
		t.Fatalf("普通截图 metadata 不正确: %+v", entry)
	}
	if entry := entries[legacyName]; entry.ID != secondID || entry.Subtitle != "旧版截图" ||
		entry.UploadedAt != "1970-01-01T00:00:00.001Z" || entry.Resolution != "legacy_1200" ||
		entry.DetailURL != site.server.URL+"/shot/"+secondID ||
		entry.ImageURL != site.server.URL+"/uploads/legacy/"+secondID[len(secondID)-2:]+"/"+legacyName {
		t.Fatalf("旧版截图 metadata 不正确: %+v", entry)
	}
	for _, name := range []string{normalName, legacyName} {
		if _, err := os.Stat(filepath.Join(cfg.DataDir, "pictures", "1970", "1", name)); err != nil {
			t.Fatalf("sync 保存的图片 %s 不可用: %v", name, err)
		}
	}

	// 用一个空数据库模拟数据库丢失，确认仅凭 sync 写出的 ids.comma 和 metadata 也能完成 import-legacy
	reimportCfg := *cfg
	reimportCfg.DBFile = filepath.Join(t.TempDir(), "reimport.db")
	if err := runImport(context.Background(), &reimportCfg); err != nil {
		t.Fatalf("import-legacy 导入 sync 写出的 metadata 失败: %v", err)
	}
	db, err := database.OpenCatalog(context.Background(), reimportCfg.DBFile)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var count int
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 2 {
		t.Fatalf("import-legacy 从 sync 写出的 metadata 导入的截图数 = %d，期望 2", count)
	}
}
