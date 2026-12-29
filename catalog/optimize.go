package main

import (
	"context"
	"fmt"
	"log"

	"anihonne/internal/database"
)

// runOptimize 合并 FTS5 段索引，减少查询时扫描的索引碎片
// ctx 用于取消数据库操作
// cfg 提供数据库文件路径
func runOptimize(ctx context.Context, cfg *config) error {
	db, err := database.OpenCatalog(ctx, cfg.DBFile)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, statement := range []string{
		`INSERT INTO anihonne_shots_fts(anihonne_shots_fts) VALUES ('optimize')`,
		`INSERT INTO anihonne_shots_pinyin_fts(anihonne_shots_pinyin_fts) VALUES ('optimize')`,
	} {
		if _, err := db.ExecContext(ctx, statement); err != nil {
			return fmt.Errorf("优化全文索引: %w", err)
		}
	}
	log.Printf("数据库全文索引优化完成")
	return nil
}
