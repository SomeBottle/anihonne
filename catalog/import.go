package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"anihonne/internal/database"
	"anihonne/internal/storage"
)

// legacyMetadata 是参考下载脚本写入 map.json 的单条元数据结构
type legacyMetadata struct {
	// ID 是截图唯一标识
	ID string `json:"id"`
	// UploadedAt 是上传时间字符串
	UploadedAt string `json:"uploaded_at"`
	// Subtitle 是原始字幕
	Subtitle string `json:"subtitle"`
	// DetailURL 是原详情页地址
	DetailURL string `json:"detail_url"`
	// ImageURL 是原图像地址
	ImageURL string `json:"image_url"`
	// Resolution 是原分辨率标记
	Resolution string `json:"resolution"`
}

// legacyRecord 是一条已经定位到本地图像文件的 legacy 待导入记录
type legacyRecord struct {
	// meta 是 map.json 中保存的元数据
	meta legacyMetadata
	// imagePath 是相对数据目录的正斜杠图像路径
	imagePath string
}

// importStats 汇总 legacy 导入各处理结果的数量
type importStats struct {
	// indexed 是成功标注并写入索引的条目数
	indexed atomic.Int64
	// skipped 是数据库中已经存在的条目数
	skipped atomic.Int64
	// rejected 是模型判定为不合法输入的条目数
	rejected atomic.Int64
	// failed 是发生读取或模型错误、留待下次重试的条目数
	failed atomic.Int64
}

// runImport 扫描现有下载脚本产生的 metadata 和图片，完成标注与索引入库
// ctx 用于取消模型请求、存储上传和数据库写入
// cfg 是 catalog 配置，必须存在 metadata 目录和已配置模型
func runImport(ctx context.Context, cfg *config) error {
	if err := cfg.validateStorage(); err != nil {
		return err
	}
	if err := cfg.validateModel(); err != nil {
		return err
	}
	startedAt := time.Now()
	log.Printf("开始导入 legacy 数据：目录 %s，模型并发 %d", cfg.DataDir, cfg.Model.Concurrency)
	records, err := collectLegacyRecords(cfg.DataDir)
	if err != nil {
		return err
	}
	log.Printf("已发现 %d 条 legacy 记录，开始检查是否已入库", len(records))
	db, err := database.OpenCatalog(ctx, cfg.DBFile)
	if err != nil {
		return err
	}
	defer db.Close()
	store, err := storage.New(cfg.storageConfig())
	if err != nil {
		return err
	}
	processor, err := newIndexer(cfg, db, store)
	if err != nil {
		return err
	}
	stats := &importStats{}
	pending := make([]legacyRecord, 0, len(records))
	for _, record := range records {
		exists, err := processor.exists(ctx, record.meta.ID)
		if err != nil {
			return err
		}
		if exists {
			stats.skipped.Add(1)
			continue
		}
		pending = append(pending, record)
	}
	log.Printf("legacy 数据扫描完成：待处理 %d，已存在 %d", len(pending), stats.skipped.Load())

	var failuresMu sync.Mutex
	failures := make([]error, 0)
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(cfg.Model.Concurrency)
	totalPending := len(pending)
	var completed atomic.Int64
	for _, record := range pending {
		if ctx.Err() != nil {
			break
		}
		item := record
		group.Go(func() error {
			err := processLegacyRecord(groupCtx, processor, cfg, item, stats)
			done := completed.Add(1)
			if err != nil {
				stats.failed.Add(1)
				failuresMu.Lock()
				failures = append(failures, fmt.Errorf("导入 %s: %w", item.meta.ID, err))
				failuresMu.Unlock()
				log.Printf("导入条目 %s 失败: %v", item.meta.ID, err)
			}
			log.Printf("legacy 导入进度 %d/%d：image_id=%s，新入库 %d，模型拒绝 %d，失败 %d",
				done, totalPending, item.meta.ID, stats.indexed.Load(), stats.rejected.Load(), stats.failed.Load())
			return nil
		})
	}
	_ = group.Wait()
	log.Printf("legacy 导入结束：待处理 %d，新入库 %d，跳过已有 %d，模型拒绝 %d，失败 %d，耗时 %s",
		totalPending, stats.indexed.Load(), stats.skipped.Load(), stats.rejected.Load(), stats.failed.Load(),
		time.Since(startedAt).Round(time.Millisecond))
	if ctx.Err() != nil {
		return ctx.Err()
	}
	if len(failures) > 0 {
		return fmt.Errorf("有 %d 个条目失败，修复后重新运行即可继续: %w", len(failures), errors.Join(failures...))
	}
	return nil
}

// collectLegacyRecords 读取 ids.comma 与全部 metadata/**/map.json，生成稳定排序的待导入列表
// dataDir 是 legacy 根目录，必须包含 metadata 目录
func collectLegacyRecords(dataDir string) ([]legacyRecord, error) {
	metadataRoot := filepath.Join(dataDir, "metadata")
	info, err := os.Stat(metadataRoot)
	if err != nil {
		return nil, fmt.Errorf("读取 legacy metadata 目录: %w", err)
	}
	if !info.IsDir() {
		return nil, fmt.Errorf("legacy metadata 路径不是目录: %s", metadataRoot)
	}
	allowedIDs, hasIDs, err := readLegacyIDs(filepath.Join(dataDir, "ids.comma"))
	if err != nil {
		return nil, err
	}
	mapFiles := make([]string, 0)
	err = filepath.WalkDir(metadataRoot, func(current string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if !entry.IsDir() && entry.Name() == "map.json" {
			mapFiles = append(mapFiles, current)
		}
		return nil
	})
	if err != nil {
		return nil, fmt.Errorf("遍历 legacy metadata: %w", err)
	}
	sort.Strings(mapFiles)
	records := make([]legacyRecord, 0)
	seenIDs := make(map[string]struct{})
	for _, mapFile := range mapFiles {
		data, err := os.ReadFile(mapFile)
		if err != nil {
			return nil, fmt.Errorf("读取 %s: %w", mapFile, err)
		}
		var entries map[string]legacyMetadata
		if err := json.Unmarshal(data, &entries); err != nil {
			return nil, fmt.Errorf("解析 %s: %w", mapFile, err)
		}
		relativeDir, err := filepath.Rel(metadataRoot, filepath.Dir(mapFile))
		if err != nil {
			return nil, fmt.Errorf("计算 metadata 相对目录: %w", err)
		}
		keys := make([]string, 0, len(entries))
		for key := range entries {
			keys = append(keys, key)
		}
		sort.Strings(keys)
		for _, key := range keys {
			meta := entries[key]
			if !shotIDPattern.MatchString(meta.ID) {
				return nil, fmt.Errorf("%s 中缺少合法 id 字段", mapFile)
			}
			if hasIDs {
				if _, ok := allowedIDs[meta.ID]; !ok {
					continue
				}
			}
			if key == "" || key == "." || key == ".." || filepath.Base(key) != key ||
				strings.ContainsAny(key, `/\:`) {
				return nil, fmt.Errorf("%s 包含非法文件名 %q", mapFile, key)
			}
			if _, duplicate := seenIDs[meta.ID]; duplicate {
				return nil, fmt.Errorf("%s 中的截图 ID %s 重复出现", mapFile, meta.ID)
			}
			seenIDs[meta.ID] = struct{}{}
			relativeSlash := filepath.ToSlash(relativeDir)
			imagePath := path.Join("pictures", relativeSlash, key)
			if relativeSlash == "." {
				imagePath = path.Join("pictures", key)
			}
			records = append(records, legacyRecord{meta: meta, imagePath: imagePath})
		}
	}
	return records, nil
}

// readLegacyIDs 读取 ids.comma 中的合法截图 ID 集合
// path 是 ids.comma 文件路径；文件不存在时 hasFile 为 false
func readLegacyIDs(path string) (ids map[string]struct{}, hasFile bool, err error) {
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return map[string]struct{}{}, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("读取 ids.comma: %w", err)
	}
	ids = make(map[string]struct{})
	raw := strings.TrimSpace(string(data))
	if raw == "" {
		return ids, true, nil
	}
	for _, value := range strings.Split(raw, ",") {
		value = strings.TrimSpace(value)
		if !shotIDPattern.MatchString(value) {
			return nil, true, fmt.Errorf("ids.comma 中存在非法截图 ID %q", value)
		}
		ids[value] = struct{}{}
	}
	return ids, true, nil
}

// processLegacyRecord 对一条 legacy 记录完成取图、标注、可选上传和索引写入
// ctx 用于取消模型调用、上传和事务
// processor 负责标注和入库
// cfg 提供数据目录以及是否上传到 S3 的信息
// record 是待处理记录
// stats 记录拒绝结果，成功和失败由外层统计
func processLegacyRecord(ctx context.Context, processor *indexer, cfg *config, record legacyRecord, stats *importStats) error {
	localPath := filepath.Join(cfg.DataDir, filepath.FromSlash(record.imagePath))
	info, err := os.Stat(localPath)
	if err != nil {
		return fmt.Errorf("读取 legacy 图像 %s: %w", localPath, err)
	}
	if info.Size() > maxImageBytes {
		return fmt.Errorf("legacy 图像超过 %d 字节", maxImageBytes)
	}
	original, err := os.ReadFile(localPath)
	if err != nil {
		return fmt.Errorf("读取 legacy 图像 %s: %w", localPath, err)
	}
	decision, err := processor.annotate(ctx, original, record.meta.Subtitle)
	if err != nil {
		return err
	}
	if decision.Rejected {
		stats.rejected.Add(1)
		log.Printf("模型判定输入不合法，跳过 legacy 截图 %s", record.meta.ID)
		return nil
	}
	if strings.EqualFold(strings.TrimSpace(cfg.ShotsStorage), "s3") {
		if err := processor.storeImage(ctx, record.imagePath, original); err != nil {
			return err
		}
	}
	indexRecord := shotRecord{
		ImageID:   record.meta.ID,
		ImagePath: record.imagePath,
		Subtitle:  record.meta.Subtitle,
		ImageURL:  record.meta.ImageURL,
	}
	if err := processor.insertShot(ctx, indexRecord, decision); err != nil {
		return err
	}
	stats.indexed.Add(1)
	return nil
}
