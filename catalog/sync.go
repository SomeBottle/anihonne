package main

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"golang.org/x/sync/errgroup"

	"anihonne/internal/database"
	"anihonne/internal/storage"
)

const (
	// syncStateVersion 是中断恢复文件的格式版本
	syncStateVersion = 1
	// syncStateFileName 是保存在数据库目录下的增量同步状态文件名
	syncStateFileName = "catalog-sync-state.json"
)

// syncStateFile 是中断恢复文件持久化的 JSON 结构
type syncStateFile struct {
	// Version 用于拒绝无法识别的旧格式
	Version int `json:"version"`
	// BaseURL 标识这个状态属于哪个 animeshot 站点
	BaseURL string `json:"base_url"`
	// StartedIDs 是本次未完成增量同步中已经发现并准备处理的新截图 ID
	StartedIDs []string `json:"started_ids"`
}

// syncCheckpoint 管理一次增量同步中途的已开始截图集合
type syncCheckpoint struct {
	// path 是状态文件路径
	path string
	// baseURL 是当前同步的站点根地址
	baseURL string
	// started 保存本次同步已发现的新截图 ID
	started map[string]struct{}
}

// loadSyncCheckpoint 读取已有状态。文件不存在时返回仅存在于内存中的新状态
// path 是状态文件路径
// baseURL 是当前站点根地址，必须与已有状态一致才能恢复
func loadSyncCheckpoint(path, baseURL string) (*syncCheckpoint, error) {
	checkpoint := &syncCheckpoint{path: path, baseURL: baseURL, started: make(map[string]struct{})}
	data, err := os.ReadFile(path)
	if os.IsNotExist(err) {
		return checkpoint, nil
	}
	if err != nil {
		return nil, fmt.Errorf("读取同步状态: %w", err)
	}
	var state syncStateFile
	if err := json.Unmarshal(data, &state); err != nil {
		return nil, fmt.Errorf("解析同步状态 %s: %w", path, err)
	}
	if state.Version != syncStateVersion {
		return nil, fmt.Errorf("不支持的同步状态版本 %d", state.Version)
	}
	if state.BaseURL != baseURL {
		return nil, fmt.Errorf("存在属于 %s 的未完成同步状态，请使用相同 --url 继续或删除 %s", state.BaseURL, path)
	}
	for _, id := range state.StartedIDs {
		checkpoint.started[id] = struct{}{}
	}
	return checkpoint, nil
}

// len 返回已开始的截图数量
func (c *syncCheckpoint) len() int {
	return len(c.started)
}

// add 把新发现的截图 ID 加入本次同步集合并立即原子落盘
// ids 是本页准备处理、尚未进入数据库的截图 ID
func (c *syncCheckpoint) add(ids []string) error {
	changed := false
	for _, id := range ids {
		if _, exists := c.started[id]; exists {
			continue
		}
		c.started[id] = struct{}{}
		changed = true
	}
	if !changed {
		return nil
	}
	ordered := make([]string, 0, len(c.started))
	for id := range c.started {
		ordered = append(ordered, id)
	}
	sort.Strings(ordered)
	state := syncStateFile{Version: syncStateVersion, BaseURL: c.baseURL, StartedIDs: ordered}
	encoded, err := json.MarshalIndent(state, "", "  ")
	if err != nil {
		return fmt.Errorf("编码同步状态: %w", err)
	}
	encoded = append(encoded, '\n')
	if err := writeFileAtomic(c.path, encoded, 0o600); err != nil {
		return fmt.Errorf("保存同步状态: %w", err)
	}
	return nil
}

// remove 在同步正常结束后删除状态文件
func (c *syncCheckpoint) remove() error {
	if err := os.Remove(c.path); err != nil && !os.IsNotExist(err) {
		return fmt.Errorf("清理同步状态: %w", err)
	}
	return nil
}

// syncStats 汇总一次同步各处理结果的数量
type syncStats struct {
	// indexed 是成功标注并写入索引的截图数
	indexed atomic.Int64
	// skipped 是数据库中已经存在而跳过的截图数
	skipped atomic.Int64
	// rejected 是模型明确判定为不合法输入的截图数
	rejected atomic.Int64
	// missing 是原图返回 404 或 410 的截图数
	missing atomic.Int64
}

// runSync 执行可中断恢复的站点增量同步
// ctx 用于取消抓取、模型调用和写库
// cfg 是已经加载完成的 catalog 配置
// options 是站点抓取范围和延迟参数
func runSync(ctx context.Context, cfg *config, options syncOptions) error {
	if err := cfg.validateStorage(); err != nil {
		return err
	}
	if err := cfg.validateModel(); err != nil {
		return err
	}
	if err := options.validate(); err != nil {
		return err
	}
	base, err := url.Parse(options.URL)
	if err != nil {
		return fmt.Errorf("解析站点 URL: %w", err)
	}
	startedAt := time.Now()
	mode := "增量"
	if options.Full {
		mode = "全量"
	}
	log.Printf("开始同步：站点 %s，模式 %s，起始页 %d，最大页数 %d，模型并发 %d",
		base.String(), mode, options.StartPage, options.MaxPages, cfg.Model.Concurrency)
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
	site := newSiteClient(base, options.DelayMin, options.DelayMax)
	defer site.close()
	if err := site.checkRobots(ctx); err != nil {
		return err
	}
	metadataWriter, err := newSyncMetadataWriter(cfg.DataDir, base)
	if err != nil {
		return err
	}

	statePath := filepath.Join(cfg.DataDir, "db", syncStateFileName)
	var checkpoint *syncCheckpoint
	if !options.Full {
		checkpoint, err = loadSyncCheckpoint(statePath, options.URL)
		if err != nil {
			return err
		}
		if checkpoint.len() > 0 {
			log.Printf("恢复未完成的增量同步：已发现 %d 张新截图", checkpoint.len())
		}
	}
	stats := &syncStats{}
	if err := crawlAndIndex(ctx, processor, site, metadataWriter, base, cfg, options, checkpoint, stats); err != nil {
		log.Printf("同步未完成：新入库 %d，跳过已有 %d，模型拒绝 %d，原图缺失 %d，耗时 %s",
			stats.indexed.Load(), stats.skipped.Load(), stats.rejected.Load(), stats.missing.Load(),
			time.Since(startedAt).Round(time.Millisecond))
		return err
	}
	if checkpoint != nil {
		if err := checkpoint.remove(); err != nil {
			return err
		}
	}
	log.Printf("同步完成：新入库 %d，跳过已有 %d，模型拒绝 %d，原图缺失 %d，耗时 %s",
		stats.indexed.Load(), stats.skipped.Load(), stats.rejected.Load(), stats.missing.Load(),
		time.Since(startedAt).Round(time.Millisecond))
	return nil
}

// crawlAndIndex 逐页解析列表并并行处理候选截图，直到遇到既有边界或扫描完指定页数
// ctx 用于取消整次同步
// processor 负责标注和写库
// site 是所有站点请求共用的限速客户端
// metadataWriter 负责把新截图写入 metadata 和 ids.comma
// base 是解析页面链接使用的站点根 URL
// cfg 提供模型并发数
// options 指定起始页、页数上限和是否全量扫描
// checkpoint 为 nil 表示全量模式，否则保存增量同步的已开始 ID
// stats 累计各处理结果的数量
func crawlAndIndex(ctx context.Context, processor *indexer, site *siteClient, metadataWriter *syncMetadataWriter, base *url.URL, cfg *config, options syncOptions, checkpoint *syncCheckpoint, stats *syncStats) error {
	page := options.StartPage
	lastPage := 0
	rangeLogged := false
	for lastPage == 0 || page <= lastPage {
		pageIndexedBefore := stats.indexed.Load()
		pageSkippedBefore := stats.skipped.Load()
		pageRejectedBefore := stats.rejected.Load()
		pageMissingBefore := stats.missing.Load()
		body, _, err := site.get(ctx, site.recentPageURL(page), false)
		if err != nil {
			return fmt.Errorf("抓取列表页 %d: %w", page, err)
		}
		shots, siteLastPage, err := parseRecent(body, base)
		if err != nil {
			return fmt.Errorf("解析列表页 %d: %w", page, err)
		}
		if siteLastPage < page {
			return fmt.Errorf("列表页 %d 的站点末页为 %d，页面范围可能已经变化", page, siteLastPage)
		}
		if lastPage == 0 {
			lastPage = siteLastPage
			if options.MaxPages > 0 && page+options.MaxPages-1 < lastPage {
				lastPage = page + options.MaxPages - 1
			}
		} else if siteLastPage < lastPage {
			lastPage = siteLastPage
		}
		if !rangeLogged {
			log.Printf("站点列表共 %d 页，本次处理第 %d 页到第 %d 页", siteLastPage, page, lastPage)
			rangeLogged = true
		}

		candidates := make([]crawlShot, 0, len(shots))
		seen := make(map[string]struct{}, len(shots))
		boundary := ""
		for _, shot := range shots {
			if _, duplicate := seen[shot.ID]; duplicate {
				continue
			}
			seen[shot.ID] = struct{}{}
			exists, err := processor.exists(ctx, shot.ID)
			if err != nil {
				return err
			}
			if options.Full {
				if exists {
					stats.skipped.Add(1)
					continue
				}
				candidates = append(candidates, shot)
				continue
			}
			_, started := checkpoint.started[shot.ID]
			if started {
				if exists {
					stats.skipped.Add(1)
				} else {
					candidates = append(candidates, shot)
				}
				continue
			}
			if exists {
				boundary = shot.ID
				break
			}
			candidates = append(candidates, shot)
		}
		if checkpoint != nil && len(candidates) > 0 {
			ids := make([]string, 0, len(candidates))
			for _, shot := range candidates {
				ids = append(ids, shot.ID)
			}
			if err := checkpoint.add(ids); err != nil {
				return err
			}
		}
		log.Printf("开始处理列表页 %d/%d：候选 %d 张", page, lastPage, len(candidates))
		if err := processSyncCandidates(ctx, processor, site, metadataWriter, cfg.Model.Concurrency, page, lastPage, candidates, stats); err != nil {
			return err
		}
		log.Printf("列表页 %d/%d 处理完成：候选 %d，新入库 %d，跳过已有 %d，模型拒绝 %d，原图缺失 %d，累计新入库 %d",
			page, lastPage, len(candidates),
			stats.indexed.Load()-pageIndexedBefore,
			stats.skipped.Load()-pageSkippedBefore,
			stats.rejected.Load()-pageRejectedBefore,
			stats.missing.Load()-pageMissingBefore,
			stats.indexed.Load())
		if boundary != "" {
			log.Printf("已到达库中已有截图 %s，增量扫描结束", boundary)
			break
		}
		page++
	}
	return nil
}

// processSyncCandidates 以配置的并发数处理同一页的候选截图
// ctx 在任一候选处理失败时会取消其余候选
// processor 负责下载后的图像标注和入库
// site 用于下载尚未保存在图像存储中的原图
// metadataWriter 负责把新截图写入 metadata 和 ids.comma
// concurrency 是最大并发任务数
// page 是当前列表页页码
// lastPage 是本次计划处理的末页页码
// candidates 是这一页中需要处理的新截图
// stats 累计成功、拒绝和缺失结果
func processSyncCandidates(ctx context.Context, processor *indexer, site *siteClient, metadataWriter *syncMetadataWriter, concurrency, page, lastPage int, candidates []crawlShot, stats *syncStats) error {
	if len(candidates) == 0 {
		return nil
	}
	group, groupCtx := errgroup.WithContext(ctx)
	group.SetLimit(concurrency)
	var completed atomic.Int64
	for _, candidate := range candidates {
		shot := candidate
		group.Go(func() error {
			if err := processSyncCandidate(groupCtx, processor, site, metadataWriter, shot, stats); err != nil {
				done := completed.Add(1)
				log.Printf("列表页 %d/%d 进度 %d/%d：截图 %s 失败: %v",
					page, lastPage, done, len(candidates), shot.ID, err)
				return fmt.Errorf("处理截图 %s: %w", shot.ID, err)
			}
			done := completed.Add(1)
			log.Printf("列表页 %d/%d 进度 %d/%d：截图 %s 已处理",
				page, lastPage, done, len(candidates), shot.ID)
			return nil
		})
	}
	return group.Wait()
}

// processSyncCandidate 完成一张截图从取图、标注到写库的完整流程
// ctx 用于取消站点请求、模型请求和数据库事务
// processor 负责标注与索引
// site 用于缺失原图时的下载
// metadataWriter 负责把新截图写入 metadata 和 ids.comma
// shot 是待处理的列表项
// stats 记录本次结果
func processSyncCandidate(ctx context.Context, processor *indexer, site *siteClient, metadataWriter *syncMetadataWriter, shot crawlShot, stats *syncStats) error {
	imagePath := buildImagePath(shot.ID, "", shot.OldLayout)
	original, stored, err := processor.readStoredImage(ctx, imagePath)
	if err != nil {
		return err
	}
	if !stored {
		data, missing, err := site.get(ctx, shot.ImageURL, true)
		if err != nil {
			return fmt.Errorf("下载原图: %w", err)
		}
		if missing {
			stats.missing.Add(1)
			log.Printf("原图不存在，跳过截图 %s: %s", shot.ID, shot.ImageURL)
			return nil
		}
		if !completeJPEG(data) {
			return fmt.Errorf("原图响应不是完整的 JPEG: %s", shot.ImageURL)
		}
		original = data
	}
	decision, err := processor.annotate(ctx, original, shot.Subtitle)
	if err != nil {
		return err
	}
	if decision.Rejected {
		stats.rejected.Add(1)
		log.Printf("模型判定输入不合法，跳过截图 %s", shot.ID)
		return nil
	}
	if !stored {
		if err := processor.storeImage(ctx, imagePath, original); err != nil {
			return err
		}
	}
	if err := metadataWriter.record(ctx, shot, imagePath); err != nil {
		return err
	}
	record := shotRecord{ImageID: shot.ID, ImagePath: imagePath, Subtitle: shot.Subtitle, ImageURL: shot.ImageURL}
	if err := processor.insertShot(ctx, record, decision); err != nil {
		return err
	}
	stats.indexed.Add(1)
	log.Printf("已入库截图 %s：image_path=%s", shot.ID, imagePath)
	return nil
}

// cuidTime 从符合 CUID v1 格式的 image_id 中解析其生成时间
// imageID 是 animeshot 截图 ID，不是 CUID 格式时返回零值
func cuidTime(imageID string) time.Time {
	if len(imageID) != 25 || imageID[0] != 'c' {
		return time.Time{}
	}
	for _, r := range imageID[1:] {
		if !(r >= '0' && r <= '9') && !(r >= 'a' && r <= 'z') {
			return time.Time{}
		}
	}
	milliseconds, err := strconv.ParseInt(imageID[1:9], 36, 64)
	if err != nil || milliseconds < 0 {
		return time.Time{}
	}
	return time.UnixMilli(milliseconds).UTC()
}

// uploadTime 优先使用元数据中的上传时间，缺失或非法时回退到 image_id 内的 CUID 时间
// uploadedAt 是 metadata 中的 uploaded_at 字段
// imageID 是截图唯一标识
func uploadTime(uploadedAt, imageID string) time.Time {
	if value := strings.TrimSpace(uploadedAt); value != "" {
		if parsed, err := time.Parse(time.RFC3339Nano, value); err == nil {
			return parsed.UTC()
		}
	}
	return cuidTime(imageID)
}

// buildImagePath 按参考下载脚本的目录布局生成新抓取截图的相对存储路径
// imageID 是合法的截图 ID
// uploadedAt 是列表元数据中的上传时间，可为空
// oldLayout 为 true 时使用 1200 后缀，否则使用 1080p 后缀
func buildImagePath(imageID, uploadedAt string, oldLayout bool) string {
	year, month := "unknown", "unknown"
	if at := uploadTime(uploadedAt, imageID); !at.IsZero() {
		year = fmt.Sprintf("%04d", at.Year())
		month = strconv.Itoa(int(at.Month()))
	}
	suffix := "1080p"
	if oldLayout {
		suffix = "1200"
	}
	return path.Join("pictures", year, month, imageID+"."+suffix+".jpg")
}
