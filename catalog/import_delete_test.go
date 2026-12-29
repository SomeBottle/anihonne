package main

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"anihonne/internal/database"
)

// seedLegacyArchive 在 dataDir 中创建一个符合参考下载脚本布局的两条 legacy 数据
// t 是当前测试
// dataDir 是模拟数据根目录
// 返回两条截图的 ID 与 map.json 路径
func seedLegacyArchive(t *testing.T, dataDir string) (string, string, string) {
	t.Helper()
	firstID := testShotID(101)
	secondID := testShotID(102)
	firstFile := firstID + ".1080p.jpg"
	secondFile := secondID + ".1200.jpg"
	picturesDir := filepath.Join(dataDir, "pictures", "2024", "1")
	if err := os.MkdirAll(picturesDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(picturesDir, firstFile), makeTestJPEG(t, 80, 45, 100), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(picturesDir, secondFile), makeTestJPEG(t, 60, 80, 140), 0o644); err != nil {
		t.Fatal(err)
	}
	metadataDir := filepath.Join(dataDir, "metadata", "2024", "1")
	if err := os.MkdirAll(metadataDir, 0o755); err != nil {
		t.Fatal(err)
	}
	mapPath := filepath.Join(metadataDir, "map.json")
	entries := map[string]legacyMetadata{
		firstFile: {
			ID: firstID, UploadedAt: "2024-01-02T03:04:05Z", Subtitle: "今天也要加油",
			ImageURL:   "https://as2.bitinn.net/uploads/01/" + firstID + ".1080p.jpg",
			Resolution: "1080p",
		},
		secondFile: {
			ID: secondID, UploadedAt: "2024-01-02T04:05:06Z", Subtitle: "旧版截图",
			ImageURL:   "https://as2.bitinn.net/uploads/legacy/02/" + secondID + ".1200.jpg",
			Resolution: "legacy_1200",
		},
	}
	encoded, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(mapPath, append(encoded, '\n'), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dataDir, "ids.comma"), []byte(firstID+","+secondID), 0o644); err != nil {
		t.Fatal(err)
	}
	return firstID, secondID, mapPath
}

// TestImportLegacyAndDeleteWithMetadata 端到端验证导入、幂等跳过、预览删除、实际删除和元数据清理
func TestImportLegacyAndDeleteWithMetadata(t *testing.T) {
	var modelCalls atomic.Int64
	model := testModelServer(t, func(w http.ResponseWriter, r *http.Request, body map[string]any) {
		modelCalls.Add(1)
		writeModelAnswer(w, validAnnotation)
	})
	cfg := newTestCatalogConfig(t, model.URL)
	firstID, secondID, mapPath := seedLegacyArchive(t, cfg.DataDir)
	if err := runImport(context.Background(), cfg); err != nil {
		t.Fatalf("runImport: %v", err)
	}
	if modelCalls.Load() != 2 {
		t.Fatalf("首次导入模型调用数 = %d，期望 2", modelCalls.Load())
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
		t.Fatalf("导入后截图数 = %d，期望 2", count)
	}
	var id1, id2 int64
	if err := db.QueryRow("SELECT id FROM anihonne_shots WHERE image_id = ?", firstID).Scan(&id1); err != nil {
		t.Fatal(err)
	}
	if err := db.QueryRow("SELECT id FROM anihonne_shots WHERE image_id = ?", secondID).Scan(&id2); err != nil {
		t.Fatal(err)
	}
	var imagePath, imageURL, subtitle, annotations string
	if err := db.QueryRow(`SELECT image_path, image_url, subtitle, annotations FROM anihonne_shots WHERE id = ?`, id2).
		Scan(&imagePath, &imageURL, &subtitle, &annotations); err != nil {
		t.Fatal(err)
	}
	if imagePath != "pictures/2024/1/"+secondID+".1200.jpg" || subtitle != "旧版截图" ||
		!strings.HasSuffix(imageURL, secondID+".1200.jpg") || !json.Valid([]byte(annotations)) {
		t.Fatalf("导入记录字段不正确: path=%q url=%q subtitle=%q annotations=%q", imagePath, imageURL, subtitle, annotations)
	}
	var usage int
	if err := db.QueryRow("SELECT usage_count FROM anihonne_tags WHERE type = 'emotions' AND label = '开心'").Scan(&usage); err != nil {
		t.Fatal(err)
	}
	if usage != 2 {
		t.Fatalf("导入后标签使用数 = %d，期望 2", usage)
	}
	// 再运行一次导入应全部视为已入库，不应重复调用模型
	if err := runImport(context.Background(), cfg); err != nil {
		t.Fatalf("第二次 runImport: %v", err)
	}
	if modelCalls.Load() != 2 {
		t.Fatalf("已导入数据不应再次调用模型，调用数 = %d", modelCalls.Load())
	}

	// 预览删除不得改变数据库、图片、ids.comma 或 map.json
	idsBefore, _ := os.ReadFile(filepath.Join(cfg.DataDir, "ids.comma"))
	mapBefore, _ := os.ReadFile(mapPath)
	if err := runDelete(context.Background(), cfg, true, true, []string{firstID}, io.Discard); err != nil {
		t.Fatalf("dry-run delete: %v", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil || count != 2 {
		t.Fatalf("dry-run 后截图数 = %d, err=%v", count, err)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, filepath.FromSlash("pictures/2024/1/"+firstID+".1080p.jpg"))); err != nil {
		t.Fatalf("dry-run 不应删除图片: %v", err)
	}
	if idsAfter, _ := os.ReadFile(filepath.Join(cfg.DataDir, "ids.comma")); string(idsAfter) != string(idsBefore) {
		t.Fatalf("dry-run 不应修改 ids.comma: %q", idsAfter)
	}
	if mapAfter, _ := os.ReadFile(mapPath); string(mapAfter) != string(mapBefore) {
		t.Fatal("dry-run 不应修改 map.json")
	}

	if err := runDelete(context.Background(), cfg, false, true, []string{firstID, firstID}, io.Discard); err != nil {
		t.Fatalf("delete: %v", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil || count != 1 {
		t.Fatalf("删除后截图数 = %d, err=%v", count, err)
	}
	var ftsCount int
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots_fts WHERE rowid = ?", id1).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 0 {
		t.Fatalf("删除后主索引仍残留 %d 行", ftsCount)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots_pinyin_fts WHERE rowid = ?", id1).Scan(&ftsCount); err != nil {
		t.Fatal(err)
	}
	if ftsCount != 0 {
		t.Fatalf("删除后拼音索引仍残留 %d 行", ftsCount)
	}
	if _, err := os.Stat(filepath.Join(cfg.DataDir, filepath.FromSlash("pictures/2024/1/"+firstID+".1080p.jpg"))); !os.IsNotExist(err) {
		t.Fatalf("删除后图片应不存在: %v", err)
	}
	if err := db.QueryRow("SELECT usage_count FROM anihonne_tags WHERE type = 'emotions' AND label = '开心'").Scan(&usage); err != nil {
		t.Fatal(err)
	}
	if usage != 1 {
		t.Fatalf("删除一条后标签 usage_count = %d，期望 1", usage)
	}
	idsAfter, err := os.ReadFile(filepath.Join(cfg.DataDir, "ids.comma"))
	if err != nil {
		t.Fatal(err)
	}
	if string(idsAfter) != secondID {
		t.Fatalf("ids.comma = %q，期望仅剩 %s", idsAfter, secondID)
	}
	mapAfter, err := os.ReadFile(mapPath)
	if err != nil {
		t.Fatal(err)
	}
	var entries map[string]legacyMetadata
	if err := json.Unmarshal(mapAfter, &entries); err != nil {
		t.Fatal(err)
	}
	if _, exists := entries[firstID+".1080p.jpg"]; exists || len(entries) != 1 {
		t.Fatalf("map.json 删除结果不正确: %s", mapAfter)
	}
	// 单条删完后清空最后一条，确认多轮删除会清空 ids.comma、metadata 与标签使用计数
	if err := runDelete(context.Background(), cfg, false, true, []string{secondID}, io.Discard); err != nil {
		t.Fatalf("delete remaining: %v", err)
	}
	if err := db.QueryRow("SELECT COUNT(*) FROM anihonne_shots").Scan(&count); err != nil || count != 0 {
		t.Fatalf("清空后截图数 = %d, err=%v", count, err)
	}
	idsAfter, err = os.ReadFile(filepath.Join(cfg.DataDir, "ids.comma"))
	if err != nil {
		t.Fatal(err)
	}
	if len(idsAfter) != 0 {
		t.Fatalf("ids.comma 应被清空，得到 %q", idsAfter)
	}
	mapAfter, err = os.ReadFile(mapPath)
	if err != nil {
		t.Fatal(err)
	}
	entries = nil
	if err := json.Unmarshal(mapAfter, &entries); err != nil || len(entries) != 0 {
		t.Fatalf("map.json 应变成空对象，得到 %s, err=%v", mapAfter, err)
	}
	if err := db.QueryRow("SELECT usage_count FROM anihonne_tags WHERE type = 'emotions' AND label = '开心'").Scan(&usage); err != nil || usage != 0 {
		t.Fatalf("清空后标签 usage_count = %d, err=%v", usage, err)
	}
	if err := runOptimize(context.Background(), cfg); err != nil {
		t.Fatalf("runOptimize: %v", err)
	}
}
