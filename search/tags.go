package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"anihonne/internal/normalize"
)

// allowedTagTypes 是 catalog 数据库约束允许的全部标签类型
var allowedTagTypes = map[string]struct{}{
	"emotions": {},
	"actions":  {},
	"tones":    {},
	"objects":  {},
}

// tagsData 是 GET /v1/tags 的 data 字段
type tagsData struct {
	// Items 是当前页标签
	Items []tag `json:"items"`
	// Pagination 是分页信息
	Pagination pagination `json:"pagination"`
}

// tagSearchParams 是经过校验的标签查询参数
type tagSearchParams struct {
	// Types 是去重并排序后的标签类型
	Types []string
	// Q 是统一规范化后的标签关键词，空字符串表示不筛选
	Q string
	// Page 是最终生效的页码
	Page int
}

// handleTags 处理已验证方法和限频的 GET /v1/tags 请求
// w 是响应写入器
// r 是当前 HTTP 请求
func (a *api) handleTags(w http.ResponseWriter, r *http.Request) {
	params, err := parseTagsRequest(r, a.cfg.TagsPaginationLimit)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	data, err := a.searchTags(r.Context(), params)
	if err != nil {
		log.Printf("处理 /v1/tags 失败: %v", err)
		writeAPIError(w, http.StatusInternalServerError, "查询标签失败")
		return
	}
	writeAPISuccess(w, data)
}

// parseTagsRequest 校验 t、q、page 查询参数并规范化 q
// r 是当前 HTTP 请求
// limit 是该接口的分页配置，这里仅用于确认配置有效
func parseTagsRequest(r *http.Request, limit int) (tagSearchParams, error) {
	result := tagSearchParams{Page: 1}
	values := r.URL.Query()
	rawTypes := values["t"]
	if len(rawTypes) == 0 {
		return result, errors.New("缺少必填查询参数 t")
	}
	seenTypes := make(map[string]struct{}, len(rawTypes))
	for _, rawType := range rawTypes {
		if _, ok := allowedTagTypes[rawType]; !ok {
			return result, fmt.Errorf("不支持的标签类型: %q", rawType)
		}
		if _, duplicate := seenTypes[rawType]; duplicate {
			continue
		}
		seenTypes[rawType] = struct{}{}
		result.Types = append(result.Types, rawType)
	}
	sort.Strings(result.Types)
	rawQ := values.Get("q")
	if utf8.RuneCountInString(rawQ) > 20 {
		return result, errors.New("q 最多只能有 20 个 Unicode 码点")
	}
	result.Q = normalize.NormalizeText(rawQ)
	rawPage := values.Get("page")
	if rawPage != "" {
		page, err := strconv.Atoi(rawPage)
		if err != nil {
			return result, errors.New("page 必须是正整数")
		}
		result.Page = page
	}
	if result.Page < 1 || result.Page > maxSearchPage {
		return result, fmt.Errorf("page 必须在 1 到 %d 之间", maxSearchPage)
	}
	if limit < 1 {
		return result, errors.New("服务分页配置必须大于 0")
	}
	return result, nil
}

// searchTags 查询指定类型下使用频率最高的标签，并按包含匹配程度排序
// ctx 用于取消数据库查询
// params 是通过校验的查询参数
func (a *api) searchTags(ctx context.Context, params tagSearchParams) (tagsData, error) {
	result := tagsData{Items: []tag{}, Pagination: pagination{Page: params.Page}}
	typePlaceholders := strings.TrimRight(strings.Repeat("?,", len(params.Types)), ",")
	arguments := make([]any, 0, len(params.Types)+4)
	for _, labelType := range params.Types {
		arguments = append(arguments, labelType)
	}
	var builder strings.Builder
	builder.WriteString(`SELECT id, type, label, usage_count FROM anihonne_tags
		WHERE type IN (` + typePlaceholders + `) AND usage_count > 0`)
	if params.Q != "" {
		builder.WriteString(` AND instr(label, ?) > 0`)
		arguments = append(arguments, params.Q)
		builder.WriteString(` ORDER BY CASE
			WHEN label = ? THEN 0
			WHEN instr(label, ?) = 1 THEN 1
			ELSE 2
		END, usage_count DESC, type ASC, label ASC`)
		arguments = append(arguments, params.Q, params.Q)
	} else {
		builder.WriteString(` ORDER BY usage_count DESC, type ASC, label ASC`)
	}
	limit := a.cfg.TagsPaginationLimit
	offset := int64(params.Page-1) * int64(limit)
	builder.WriteString(` LIMIT ? OFFSET ?`)
	arguments = append(arguments, int64(limit)+1, offset)
	rows, err := a.db.QueryContext(ctx, builder.String(), arguments...)
	if err != nil {
		return result, fmt.Errorf("查询标签: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var item tag
		if err := rows.Scan(&item.ID, &item.Type, &item.Label, &item.UsageCount); err != nil {
			return result, fmt.Errorf("读取标签: %w", err)
		}
		result.Items = append(result.Items, item)
	}
	if err := rows.Err(); err != nil {
		return result, fmt.Errorf("遍历标签: %w", err)
	}
	if len(result.Items) > limit {
		result.Items = result.Items[:limit]
		result.Pagination.HasMore = true
	}
	return result, nil
}
