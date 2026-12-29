package main

import (
	"context"
	"database/sql"
	"fmt"
	"io"

	"anihonne/internal/normalize"
	"anihonne/internal/storage"
)

// maxImageBytes 是读取一张归档图像允许占用的最大内存字节数
const maxImageBytes = 64 << 20

// shotRecord 是写入数据库或从存储中查找截图所需的记录
type shotRecord struct {
	// ImageID 是 animeshot 的截图唯一标识
	ImageID string
	// ImagePath 是相对数据目录或 S3 存储桶根部的图像路径
	ImagePath string
	// Subtitle 是原始字幕
	Subtitle string
	// ImageURL 是图像源地址，可为空
	ImageURL string
}

// indexer 负责执行图像预处理、模型标注和单条索引的原子写入
type indexer struct {
	// cfg 提供图像预处理参数
	cfg *config
	// db 是 catalog 的读写数据库连接
	db *sql.DB
	// store 是保存原图的本地或 S3 存储
	store storage.Store
	// model 是多模态标注客户端
	model *modelClient
}

// newIndexer 创建索引处理器并初始化模型客户端
// cfg 是已经校验过的完整配置
// db 是已经初始化的 catalog 数据库
// store 是图像存储实现
func newIndexer(cfg *config, db *sql.DB, store storage.Store) (*indexer, error) {
	client, err := newModelClient(cfg, db)
	if err != nil {
		return nil, err
	}
	return &indexer{cfg: cfg, db: db, store: store, model: client}, nil
}

// exists 判断 image_id 是否已经进入索引
// ctx 用于取消查询
// imageID 是 animeshot 截图 ID
func (ix *indexer) exists(ctx context.Context, imageID string) (bool, error) {
	var id int64
	err := ix.db.QueryRowContext(ctx, "SELECT id FROM anihonne_shots WHERE image_id = ?", imageID).Scan(&id)
	if err == sql.ErrNoRows {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("查询截图是否已入库: %w", err)
	}
	return true, nil
}

// annotate 先缩放压缩图像，再调用多模态模型进行标注
// ctx 用于取消模型请求
// original 是未经处理的原始图像字节
// subtitle 是图像对应的字幕
func (ix *indexer) annotate(ctx context.Context, original []byte, subtitle string) (annotationDecision, error) {
	prepared, err := prepareModelImage(original, ix.cfg.Model.ImageShortSide, ix.cfg.Model.ImageQuality)
	if err != nil {
		return annotationDecision{}, err
	}
	return ix.model.annotate(ctx, prepared, subtitle)
}

// storeImage 把原图写入配置的图像存储
// ctx 用于取消上传请求
// imagePath 是相对存储路径
// original 是完整原图字节
func (ix *indexer) storeImage(ctx context.Context, imagePath string, original []byte) error {
	return ix.store.Put(ctx, imagePath, original, "image/jpeg")
}

// readStoredImage 从图像存储读取已存在的原图，达到大小上限时返回错误
// ctx 用于取消远程读取
// imagePath 是相对存储路径
// 返回值中的 bool 表示对象是否存在
func (ix *indexer) readStoredImage(ctx context.Context, imagePath string) ([]byte, bool, error) {
	exists, err := ix.store.Exists(ctx, imagePath)
	if err != nil || !exists {
		return nil, exists, err
	}
	reader, err := ix.store.Open(ctx, imagePath)
	if err != nil {
		return nil, true, err
	}
	defer reader.Close()
	data, err := io.ReadAll(io.LimitReader(reader, maxImageBytes+1))
	if err != nil {
		return nil, true, fmt.Errorf("读取已存储图像: %w", err)
	}
	if len(data) > maxImageBytes {
		return nil, true, fmt.Errorf("已存储图像超过 %d 字节", maxImageBytes)
	}
	return data, true, nil
}

// insertShot 在一个事务中写入原表、主索引、拼音索引、标签和关联表
// ctx 用于取消写事务
// record 是截图基础信息
// decision 是通过校验的模型标注结果
func (ix *indexer) insertShot(ctx context.Context, record shotRecord, decision annotationDecision) error {
	tx, err := ix.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("开始索引写入事务: %w", err)
	}
	defer tx.Rollback()

	imageURL := sql.NullString{String: record.ImageURL, Valid: record.ImageURL != ""}
	result, err := tx.ExecContext(ctx, `INSERT INTO anihonne_shots
		(image_id, image_path, subtitle, annotations, image_url)
		VALUES (?, ?, ?, ?, ?)`,
		record.ImageID, record.ImagePath, record.Subtitle, decision.Raw, imageURL)
	if err != nil {
		return fmt.Errorf("写入截图原始数据: %w", err)
	}
	shotID, err := result.LastInsertId()
	if err != nil {
		return fmt.Errorf("获取截图数据库 ID: %w", err)
	}
	normalizedSubtitle := normalize.NormalizeText(record.Subtitle)
	_, err = tx.ExecContext(ctx, `INSERT INTO anihonne_shots_fts
		(rowid, subtitle, emotions, actions, tones, objects, meaning, intents, search_queries)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		shotID,
		normalizedSubtitle,
		normalize.JoinList(decision.Normalized.Emotions),
		normalize.JoinList(decision.Normalized.Actions),
		normalize.JoinList(decision.Normalized.Tones),
		normalize.JoinList(decision.Normalized.Objects),
		decision.Normalized.Meaning,
		normalize.JoinList(decision.Normalized.Intents),
		normalize.JoinList(decision.Normalized.SearchQueries),
	)
	if err != nil {
		return fmt.Errorf("写入主全文索引: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO anihonne_shots_pinyin_fts (rowid, subtitle) VALUES (?, ?)`,
		shotID, normalizedSubtitle); err != nil {
		return fmt.Errorf("写入拼音全文索引: %w", err)
	}
	tagGroups := []struct {
		kind   string
		labels []string
	}{
		{"emotions", decision.Normalized.Emotions},
		{"actions", decision.Normalized.Actions},
		{"tones", decision.Normalized.Tones},
		{"objects", decision.Normalized.Objects},
	}
	for _, group := range tagGroups {
		for _, label := range group.labels {
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO anihonne_tags (type, label) VALUES (?, ?)`,
				group.kind, label); err != nil {
				return fmt.Errorf("写入 %s 标签: %w", group.kind, err)
			}
			if _, err := tx.ExecContext(ctx, `INSERT OR IGNORE INTO anihonne_shots_tags_rel (shot_id, tag_id)
				SELECT ?, id FROM anihonne_tags WHERE type = ? AND label = ?`, shotID, group.kind, label); err != nil {
				return fmt.Errorf("关联截图与标签: %w", err)
			}
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("提交索引写入事务: %w", err)
	}
	return nil
}
