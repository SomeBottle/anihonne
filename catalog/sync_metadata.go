package main

import (
	"context"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
)

// syncMetadataWriter 管理 sync 写入的每月 metadata map.json 和 ids.comma
type syncMetadataWriter struct {
	// dataDir 是保存 metadata 和 ids.comma 的本地数据目录
	dataDir string
	// baseURL 是当前同步站点根地址，用于生成详情页地址
	baseURL *url.URL
	// mu 串行化并发截图更新 metadata 和 ids.comma 的过程
	mu sync.Mutex
	// ids 是已经登记到 ids.comma 的截图 ID 集合
	ids map[string]struct{}
}

// newSyncMetadataWriter 读取现有 ids.comma，创建 sync 用的元数据写入器
// dataDir 是保存 metadata 和 ids.comma 的本地数据目录
// baseURL 是当前同步站点根地址
func newSyncMetadataWriter(dataDir string, baseURL *url.URL) (*syncMetadataWriter, error) {
	ids, _, err := readShotIDs(filepath.Join(dataDir, "ids.comma"))
	if err != nil {
		return nil, fmt.Errorf("读取 ids.comma: %w", err)
	}
	return &syncMetadataWriter{dataDir: dataDir, baseURL: baseURL, ids: ids}, nil
}

// record 把原图已经写入存储的截图写入月度 metadata map.json，并登记到 ids.comma
// ctx 用于在开始写入前响应取消信号
// shot 是已经完成标注的站点截图
// imagePath 是图像在存储中的相对路径
func (a *syncMetadataWriter) record(ctx context.Context, shot crawlShot, imagePath string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	normalized := path.Clean(strings.ReplaceAll(imagePath, "\\", "/"))
	normalized = strings.TrimPrefix(normalized, "/")
	if !strings.HasPrefix(normalized, "pictures/") {
		return fmt.Errorf("同步图片路径不在 pictures 目录下: %s", imagePath)
	}
	relativeDir := path.Dir(strings.TrimPrefix(normalized, "pictures/"))
	mapPath := filepath.Join(a.dataDir, "metadata", filepath.FromSlash(relativeDir), "map.json")
	imageName := path.Base(normalized)

	uploadedAt := ""
	if at := uploadTime("", shot.ID); !at.IsZero() {
		uploadedAt = at.UTC().Format("2006-01-02T15:04:05.000") + "Z"
	}
	resolution := "1080p"
	if shot.OldLayout {
		resolution = "legacy_1200"
	}
	metadata := shotMetadata{
		ID:         shot.ID,
		UploadedAt: uploadedAt,
		Subtitle:   shot.Subtitle,
		DetailURL:  a.baseURL.ResolveReference(&url.URL{Path: "/shot/" + shot.ID}).String(),
		ImageURL:   shot.ImageURL,
		Resolution: resolution,
	}
	encodedMetadata, err := json.Marshal(metadata)
	if err != nil {
		return fmt.Errorf("编码截图 metadata %s: %w", shot.ID, err)
	}

	a.mu.Lock()
	defer a.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return err
	}

	entries := make(map[string]json.RawMessage)
	data, err := os.ReadFile(mapPath)
	if err == nil {
		if err := json.Unmarshal(data, &entries); err != nil {
			return fmt.Errorf("解析 metadata 文件 %s: %w", mapPath, err)
		}
		if entries == nil {
			entries = make(map[string]json.RawMessage)
		}
	} else if !os.IsNotExist(err) {
		return fmt.Errorf("读取 metadata 文件 %s: %w", mapPath, err)
	}
	entries[imageName] = encodedMetadata
	encodedEntries, err := json.MarshalIndent(entries, "", "  ")
	if err != nil {
		return fmt.Errorf("编码 metadata 文件 %s: %w", mapPath, err)
	}
	encodedEntries = append(encodedEntries, '\n')
	if err := writeFileAtomic(mapPath, encodedEntries, 0o644); err != nil {
		return fmt.Errorf("写回 metadata 文件 %s: %w", mapPath, err)
	}

	if _, exists := a.ids[shot.ID]; exists {
		return nil
	}
	ids := make([]string, 0, len(a.ids)+1)
	for id := range a.ids {
		ids = append(ids, id)
	}
	ids = append(ids, shot.ID)
	sort.Strings(ids)
	if err := writeFileAtomic(filepath.Join(a.dataDir, "ids.comma"), []byte(strings.Join(ids, ",")), 0o644); err != nil {
		return fmt.Errorf("写回 ids.comma: %w", err)
	}
	a.ids[shot.ID] = struct{}{}
	return nil
}
