package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"anihonne/internal/database"
	"anihonne/internal/storage"
)

// deletableShot 是删除流程需要的一条截图定位信息
type deletableShot struct {
	// id 是截图在数据库中的主键
	id int64
	// imageID 是 animeshot 截图唯一标识
	imageID string
	// imagePath 是相对图像存储根部的路径
	imagePath string
}

// runDelete 按 image_id 删除截图索引、全文索引、关联及可选的图像和 legacy 元数据
// ctx 用于取消查询、事务和存储删除请求
// cfg 是 catalog 配置
// dryRun 为 true 时只打印将删除的条目，不修改任何数据
// deleteMeta 为 true 时同时从 ids.comma 与 metadata map.json 中移除条目
// imageIDs 是待删除的截图唯一标识，可以重复或包含前后空白
// output 接收预览和删除结果
func runDelete(ctx context.Context, cfg *config, dryRun, deleteMeta bool, imageIDs []string, output io.Writer) error {
	if err := cfg.validateStorage(); err != nil {
		return err
	}
	ids := make([]string, 0, len(imageIDs))
	seen := make(map[string]struct{}, len(imageIDs))
	for _, raw := range imageIDs {
		imageID := strings.TrimSpace(raw)
		if imageID == "" {
			return fmt.Errorf("image_id 不能为空: %q", raw)
		}
		if _, duplicate := seen[imageID]; duplicate {
			continue
		}
		seen[imageID] = struct{}{}
		ids = append(ids, imageID)
	}
	if len(ids) == 0 {
		return errors.New("至少需要提供一个 IMAGE_ID")
	}
	startedAt := time.Now()
	log.Printf("开始删除：请求 %d 个 image_id，dry-run=%t，delete-meta=%t", len(ids), dryRun, deleteMeta)
	db, err := database.OpenCatalog(ctx, cfg.DBFile)
	if err != nil {
		return err
	}
	defer db.Close()
	var store storage.Store
	if !dryRun {
		store, err = storage.New(cfg.storageConfig())
		if err != nil {
			return err
		}
	}

	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始删除事务: %w", err)
	}
	defer tx.Rollback()
	entries, err := selectShotsForDelete(ctx, tx, ids)
	if err != nil {
		return err
	}
	found := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		found[entry.imageID] = struct{}{}
	}
	for _, imageID := range ids {
		if _, ok := found[imageID]; !ok {
			log.Printf("未找到 image_id，跳过: %s", imageID)
		}
	}
	missingCount := len(ids) - len(entries)
	log.Printf("删除查询完成：匹配 %d 条，未找到 %d 个", len(entries), missingCount)
	if dryRun {
		for _, entry := range entries {
			fmt.Fprintf(output, "[dry-run] 将删除 id=%d image_id=%s image_path=%s\n", entry.id, entry.imageID, entry.imagePath)
		}
		if len(entries) == 0 {
			fmt.Fprintln(output, "[dry-run] 没有匹配的截图")
		}
		log.Printf("dry-run 完成：将删除 %d 条，未找到 %d 个，耗时 %s",
			len(entries), missingCount, time.Since(startedAt).Round(time.Millisecond))
		return nil
	}
	if len(entries) == 0 {
		log.Printf("没有匹配的截图，无需删除，耗时 %s", time.Since(startedAt).Round(time.Millisecond))
		return nil
	}
	if err := deleteShotIndexes(ctx, tx, entries); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交删除事务: %w", err)
	}
	log.Printf("数据库索引已删除 %d 条，开始清理图像文件", len(entries))

	var cleanupErrors []error
	deletedImages := 0
	for index, entry := range entries {
		if err := store.Delete(ctx, entry.imagePath); err != nil {
			log.Printf("删除图像失败（%d/%d）：image_id=%s image_path=%s: %v",
				index+1, len(entries), entry.imageID, entry.imagePath, err)
			cleanupErrors = append(cleanupErrors, fmt.Errorf("删除图像 %s: %w", entry.imagePath, err))
			continue
		}
		deletedImages++
		log.Printf("删除图像进度 %d/%d：image_id=%s image_path=%s",
			index+1, len(entries), entry.imageID, entry.imagePath)
		fmt.Fprintf(output, "已删除: image_id=%s image_path=%s\n", entry.imageID, entry.imagePath)
	}
	if deleteMeta {
		log.Printf("开始清理 legacy 元数据和 ids.comma")
		if err := removeLegacyMetadata(cfg.DataDir, entries); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
		if err := removeLegacyIDs(cfg.DataDir, entries); err != nil {
			cleanupErrors = append(cleanupErrors, err)
		}
	}
	if len(cleanupErrors) > 0 {
		log.Printf("删除完成但存在清理错误：匹配 %d 条，图像删除成功 %d 条，错误 %d 个，耗时 %s",
			len(entries), deletedImages, len(cleanupErrors),
			time.Since(startedAt).Round(time.Millisecond))
		return fmt.Errorf("索引已删除，但部分后续清理失败: %w", errors.Join(cleanupErrors...))
	}
	log.Printf("删除完成：匹配 %d 条，图像删除 %d 条，未找到 %d 个，耗时 %s",
		len(entries), deletedImages, missingCount, time.Since(startedAt).Round(time.Millisecond))
	return nil
}

// selectShotsForDelete 在事务中按 image_id 查询待删除条目并稳定排序
// ctx 用于取消查询
// tx 是已经开启的删除事务
// ids 是去重后的 image_id 列表
func selectShotsForDelete(ctx context.Context, tx *sql.Tx, ids []string) ([]deletableShot, error) {
	placeholders := strings.TrimRight(strings.Repeat("?,", len(ids)), ",")
	arguments := make([]any, len(ids))
	for index, id := range ids {
		arguments[index] = id
	}
	rows, err := tx.QueryContext(ctx, `SELECT id, image_id, image_path
		FROM anihonne_shots WHERE image_id IN (`+placeholders+`) ORDER BY id ASC`, arguments...)
	if err != nil {
		return nil, fmt.Errorf("查询待删除截图: %w", err)
	}
	defer rows.Close()
	entries := make([]deletableShot, 0, len(ids))
	for rows.Next() {
		var entry deletableShot
		if err := rows.Scan(&entry.id, &entry.imageID, &entry.imagePath); err != nil {
			return nil, fmt.Errorf("读取待删除截图: %w", err)
		}
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历待删除截图: %w", err)
	}
	return entries, nil
}

// deleteShotIndexes 在事务内删除两条全文索引与原始记录，标签关联由外键级联清理
// ctx 用于取消删除语句
// tx 是删除事务
// entries 是本事务已查询到的待删除条目
func deleteShotIndexes(ctx context.Context, tx *sql.Tx, entries []deletableShot) error {
	placeholders := strings.TrimRight(strings.Repeat("?,", len(entries)), ",")
	arguments := make([]any, len(entries))
	for index, entry := range entries {
		arguments[index] = entry.id
	}
	for _, table := range []string{"anihonne_shots_fts", "anihonne_shots_pinyin_fts", "anihonne_shots"} {
		query := `DELETE FROM ` + table + ` WHERE ` + map[string]string{
			"anihonne_shots_fts":        "rowid",
			"anihonne_shots_pinyin_fts": "rowid",
			"anihonne_shots":            "id",
		}[table] + ` IN (` + placeholders + `)`
		if _, err := tx.ExecContext(ctx, query, arguments...); err != nil {
			return fmt.Errorf("删除 %s: %w", table, err)
		}
	}
	return nil
}

// removeLegacyMetadata 从每个受影响月份 map.json 中删除对应图片文件名
// dataDir 是 legacy 数据根目录
// entries 是已经从数据库删除的条目
func removeLegacyMetadata(dataDir string, entries []deletableShot) error {
	updates := make(map[string]map[string]struct{})
	for _, entry := range entries {
		normalized := strings.TrimPrefix(path.Clean(strings.ReplaceAll(entry.imagePath, "\\", "/")), "/")
		if !strings.HasPrefix(normalized, "pictures/") {
			continue
		}
		relativeDir := path.Dir(strings.TrimPrefix(normalized, "pictures/"))
		metaFile := filepath.Join(dataDir, "metadata", filepath.FromSlash(relativeDir), "map.json")
		if updates[metaFile] == nil {
			updates[metaFile] = make(map[string]struct{})
		}
		updates[metaFile][path.Base(normalized)] = struct{}{}
	}
	files := make([]string, 0, len(updates))
	for file := range updates {
		files = append(files, file)
	}
	sort.Strings(files)
	var allErrors []error
	for _, file := range files {
		data, err := os.ReadFile(file)
		if os.IsNotExist(err) {
			continue
		}
		if err != nil {
			allErrors = append(allErrors, fmt.Errorf("读取 %s: %w", file, err))
			continue
		}
		var entriesMap map[string]json.RawMessage
		if err := json.Unmarshal(data, &entriesMap); err != nil {
			allErrors = append(allErrors, fmt.Errorf("解析 %s: %w", file, err))
			continue
		}
		for key := range updates[file] {
			delete(entriesMap, key)
		}
		encoded, err := json.MarshalIndent(entriesMap, "", "  ")
		if err != nil {
			allErrors = append(allErrors, fmt.Errorf("编码 %s: %w", file, err))
			continue
		}
		encoded = append(encoded, '\n')
		if err := writeFileAtomic(file, encoded, 0o644); err != nil {
			allErrors = append(allErrors, fmt.Errorf("写回 %s: %w", file, err))
		}
	}
	return errors.Join(allErrors...)
}

// removeLegacyIDs 从 ids.comma 中移除已删除的截图 ID，并原子写回文件
// dataDir 是 legacy 数据根目录
// entries 是已经从数据库删除的条目
func removeLegacyIDs(dataDir string, entries []deletableShot) error {
	file := filepath.Join(dataDir, "ids.comma")
	data, err := os.ReadFile(file)
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return fmt.Errorf("读取 ids.comma: %w", err)
	}
	remove := make(map[string]struct{}, len(entries))
	for _, entry := range entries {
		remove[entry.imageID] = struct{}{}
	}
	raw := strings.TrimSpace(string(data))
	kept := make([]string, 0)
	if raw != "" {
		for _, value := range strings.Split(raw, ",") {
			value = strings.TrimSpace(value)
			if value == "" {
				continue
			}
			if _, deleted := remove[value]; deleted {
				continue
			}
			kept = append(kept, value)
		}
	}
	if err := writeFileAtomic(file, []byte(strings.Join(kept, ",")), 0o644); err != nil {
		return fmt.Errorf("写回 ids.comma: %w", err)
	}
	return nil
}
