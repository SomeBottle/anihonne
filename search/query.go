package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"strings"
	"unicode/utf8"

	"anihonne/internal/normalize"
)

const (
	// maxQueryBodyBytes 是 POST /v1/query 请求体允许的最大字节数
	maxQueryBodyBytes = 64 << 10
	// sourceShotBaseURL 是 animeshot 详情页的固定前缀
	sourceShotBaseURL = "https://as2.bitinn.net/shot/"
)

var (
	// errInvalidSearchQuery 表示 simple_query() 无法把输入转换为合法的 FTS5 表达式
	errInvalidSearchQuery = errors.New("查询表达式不合法")
)

// queryRequest 是 POST /v1/query 的 JSON 表单
type queryRequest struct {
	// Q 是用户输入的查询文本，可为空
	Q string `json:"q"`
	// Filters 是可选的筛选条件
	Filters *queryFilters `json:"filters"`
	// Page 是可选页码，nil 表示未提供并使用第 1 页
	Page *int `json:"page"`
}

// queryFilters 是查询接口当前支持的筛选字段
type queryFilters struct {
	// Tags 是要求同时包含的标签 ID 列表
	Tags []int64 `json:"tags"`
}

// parsedQuery 保存通过校验并规范化后的查询参数
type parsedQuery struct {
	// Q 是经过统一规范化后的查询文本
	Q string
	// Tags 是去重并校验为正整数的标签 ID
	Tags []int64
	// Page 是最终生效的页码
	Page int
}

// queryItem 是查询结果中的单张截图
type queryItem struct {
	// ImageID 是截图唯一标识
	ImageID string `json:"image_id"`
	// SourceURL 是 animeshot 详情页 URL
	SourceURL string `json:"source_url"`
	// ImageURL 是可由客户端访问的图像 URL
	ImageURL string `json:"image_url"`
	// Subtitle 是原始字幕
	Subtitle string `json:"subtitle"`
	// Tags 是截图关联的全部标签，按类型、使用频率和文本排序
	Tags []tag `json:"tags"`
	// CreatedAt 是条目创建时间，Unix 秒
	CreatedAt int64 `json:"created_at"`
}

// queryData 是 query 接口的 data 字段
type queryData struct {
	// Items 是当前页的截图列表
	Items []queryItem `json:"items"`
	// Pagination 是分页信息
	Pagination pagination `json:"pagination"`
}

// shotRow 是查询截图主表得到的中间行
type shotRow struct {
	// id 是截图主键，用于批量查询关联标签
	id int64
	// imageID 是截图唯一标识
	imageID string
	// imagePath 是相对图像路径
	imagePath string
	// imageURL 是数据库保存的原始图像地址，可能为 NULL
	imageURL sql.NullString
	// subtitle 是原始字幕
	subtitle string
	// createdAt 是创建时间，Unix 秒
	createdAt int64
}

// handleQuery 处理已验证方法和限频的 POST /v1/query 请求
// w 是响应写入器
// r 是当前 HTTP 请求
func (a *api) handleQuery(w http.ResponseWriter, r *http.Request) {
	params, err := parseQueryRequest(r, a.cfg.QueryPaginationLimit)
	if err != nil {
		writeAPIError(w, http.StatusBadRequest, err.Error())
		return
	}
	data, err := a.searchShots(r.Context(), params)
	if err != nil {
		if errors.Is(err, errInvalidSearchQuery) {
			writeAPIError(w, http.StatusBadRequest, err.Error())
			return
		}
		log.Printf("处理 /v1/query 失败: %v", err)
		writeAPIError(w, http.StatusInternalServerError, "查询失败")
		return
	}
	writeAPISuccess(w, data)
}

// parseQueryRequest 读取并校验查询 JSON 请求体，同时按 catalog 规则规范化查询文本
// r 是当前 HTTP 请求，读取后请求体会被耗尽
// limit 是服务端为该接口配置的分页大小，仅用于确认运行配置有效
func parseQueryRequest(r *http.Request, limit int) (parsedQuery, error) {
	result := parsedQuery{}
	body, err := io.ReadAll(io.LimitReader(r.Body, maxQueryBodyBytes+1))
	if err != nil {
		return result, fmt.Errorf("读取请求体失败: %w", err)
	}
	if len(body) > maxQueryBodyBytes {
		return result, fmt.Errorf("请求体超过 %d 字节", maxQueryBodyBytes)
	}
	trimmed := bytes.TrimSpace(body)
	if len(trimmed) == 0 {
		return result, errors.New("请求体必须是 JSON 对象")
	}
	if trimmed[0] != '{' {
		return result, errors.New("请求体必须是 JSON 对象")
	}
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	decoder.DisallowUnknownFields()
	var request queryRequest
	if err := decoder.Decode(&request); err != nil {
		return result, fmt.Errorf("请求体不是合法的查询表单: %w", err)
	}
	if err := ensureSingleJSONValue(decoder); err != nil {
		return result, err
	}
	if utf8.RuneCountInString(request.Q) > 50 {
		return result, errors.New("q 最多只能有 50 个 Unicode 码点")
	}
	result.Q = normalize.NormalizeText(request.Q)
	result.Page = 1
	if request.Page != nil {
		result.Page = *request.Page
		if result.Page < 1 || result.Page > maxSearchPage {
			return result, fmt.Errorf("page 必须在 1 到 %d 之间", maxSearchPage)
		}
	}
	seen := make(map[int64]struct{})
	if request.Filters != nil {
		for _, tagID := range request.Filters.Tags {
			if tagID <= 0 {
				return result, errors.New("filters.tags 中的标签 ID 必须是正整数")
			}
			if _, duplicate := seen[tagID]; duplicate {
				continue
			}
			seen[tagID] = struct{}{}
			result.Tags = append(result.Tags, tagID)
		}
	}
	if len(result.Tags) > 10 {
		return result, errors.New("filters.tags 去重后最多只能有 10 个标签 ID")
	}
	if limit < 1 {
		return result, errors.New("服务分页配置必须大于 0")
	}
	return result, nil
}

// ensureSingleJSONValue 确认解码器在第一个 JSON 值之后只剩允许的空白
// decoder 是已经解码过第一个值的 JSON 解码器
func ensureSingleJSONValue(decoder *json.Decoder) error {
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		if err == nil {
			return errors.New("请求体只能包含一个 JSON 对象")
		}
		return fmt.Errorf("请求体 JSON 结尾有多余内容: %w", err)
	}
	return nil
}

// searchShots 在一个读事务中完成截图分页查询和关联标签的批量加载
// ctx 用于取消查询和事务
// params 是通过校验的规范化查询条件
func (a *api) searchShots(ctx context.Context, params parsedQuery) (queryData, error) {
	result := queryData{Items: []queryItem{}, Pagination: pagination{Page: params.Page}}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("开始查询事务: %w", err)
	}
	defer tx.Rollback()

	match := ""
	usesJieba := false
	if params.Q != "" {
		var err error
		match, err = buildMatchExpression(ctx, tx, params.Q, true)
		if err != nil {
			return result, err
		}
		if match != "" {
			usesJieba = true
		} else {
			match, err = buildMatchExpression(ctx, tx, params.Q, false)
			if err != nil {
				return result, err
			}
			if match == "" {
				return result, nil
			}
		}
	}

	limit := a.cfg.QueryPaginationLimit
	offset := int64(params.Page-1) * int64(limit)
	rows, err := queryShotPage(ctx, tx, match, params.Tags, int64(limit)+1, offset)
	if err != nil {
		return result, classifyQueryError(err)
	}
	if usesJieba && len(rows) == 0 {
		// 只有 jieba 在当前查询和标签筛选下完全没有结果时才回退逐字查询
		// 后续页为空时通过查询第一页确认究竟是词级分词无命中，还是仅仅翻过了末页
		noJiebaHits := offset == 0
		if !noJiebaHits {
			probe, probeErr := queryShotPage(ctx, tx, match, params.Tags, 1, 0)
			if probeErr != nil {
				return result, classifyQueryError(probeErr)
			}
			noJiebaHits = len(probe) == 0
		}
		if noJiebaHits {
			fallback, fallbackErr := buildMatchExpression(ctx, tx, params.Q, false)
			if fallbackErr != nil {
				return result, fallbackErr
			}
			if fallback != "" {
				rows, err = queryShotPage(ctx, tx, fallback, params.Tags, int64(limit)+1, offset)
				if err != nil {
					return result, classifyQueryError(err)
				}
			}
		}
	}
	hasMore := len(rows) > limit
	if hasMore {
		rows = rows[:limit]
	}
	result.Pagination.HasMore = hasMore
	if len(rows) == 0 {
		return result, nil
	}
	shotIDs := make([]int64, len(rows))
	for index, row := range rows {
		shotIDs[index] = row.id
	}
	tagsByShot, err := queryTagsForShots(ctx, tx, shotIDs)
	if err != nil {
		return result, err
	}
	result.Items = make([]queryItem, 0, len(rows))
	for _, row := range rows {
		tags := tagsByShot[row.id]
		if tags == nil {
			tags = []tag{}
		}
		result.Items = append(result.Items, queryItem{
			ImageID:   row.imageID,
			SourceURL: sourceShotBaseURL + url.PathEscape(row.imageID),
			ImageURL:  a.publicImageURL(row.imagePath, row.imageURL),
			Subtitle:  row.subtitle,
			Tags:      tags,
			CreatedAt: row.createdAt,
		})
	}
	return result, nil
}

// buildMatchExpression 调用 simple 扩展生成 FTS5 MATCH 表达式
// ctx 用于取消查询
// tx 是当前读事务
// q 是已经规范化的用户查询
// useJieba 为 true 时使用词级 jieba_query，否则使用逐字 simple_query
func buildMatchExpression(ctx context.Context, tx *sql.Tx, q string, useJieba bool) (string, error) {
	function := "simple_query"
	if useJieba {
		function = "jieba_query"
	}
	var expression sql.NullString
	if err := tx.QueryRowContext(ctx, "SELECT "+function+"(?)", q).Scan(&expression); err != nil {
		return "", classifyQueryError(fmt.Errorf("生成全文检索表达式: %w", err))
	}
	return strings.TrimSpace(expression.String), nil
}

// classifyQueryError 将通过 HTTP 请求触发的 FTS5 语法错误标记为可返回 400 的错误
// err 是生成或执行 MATCH 表达式时的错误
func classifyQueryError(err error) error {
	if err == nil {
		return nil
	}
	if isFTSQueryError(err) {
		return fmt.Errorf("%w: %v", errInvalidSearchQuery, err)
	}
	return err
}

// isFTSQueryError 判断错误是否由无法解析的 FTS5 MATCH 表达式引起，而非数据库故障
// err 是 simple_query、jieba_query 或 FTS5 查询返回的错误
func isFTSQueryError(err error) bool {
	message := strings.ToLower(err.Error())
	for _, marker := range []string{"fts5: syntax error", "malformed match", "unterminated string", "unrecognized token"} {
		if strings.Contains(message, marker) {
			return true
		}
	}
	return false
}

// queryShotPage 根据是否存在全文条件选择普通倒序查询或 FTS5 分级查询
// ctx 用于取消查询
// tx 是当前读事务
// match 是 jieba_query 或 simple_query 生成的 FTS5 表达式，空字符串表示绕过全文索引
// tags 是必须同时命中的标签 ID
// fetchLimit 是 LIMIT 参数，调用方额外加一以判断 has_more
// offset 是 OFFSET 参数
func queryShotPage(ctx context.Context, tx *sql.Tx, match string, tags []int64, fetchLimit, offset int64) ([]shotRow, error) {
	arguments := make([]any, 0, 2+len(tags)+1+2)
	var query string
	tagFilter := ""
	if len(tags) > 0 {
		tagPlaceholders := strings.TrimRight(strings.Repeat("?,", len(tags)), ",")
		tagFilter = ` AND s.id IN (
			SELECT r.shot_id FROM anihonne_shots_tags_rel AS r
			WHERE r.tag_id IN (` + tagPlaceholders + `)
			GROUP BY r.shot_id
			HAVING COUNT(*) = ?
		)`
	}
	if match == "" {
		var builder strings.Builder
		builder.WriteString(`SELECT s.id, s.image_id, s.image_path, s.image_url, s.subtitle, s.created_at
			FROM anihonne_shots AS s WHERE 1 = 1`)
		if len(tags) > 0 {
			builder.WriteString(tagFilter)
			for _, tagID := range tags {
				arguments = append(arguments, tagID)
			}
			arguments = append(arguments, len(tags))
		}
		builder.WriteString(` ORDER BY s.created_at DESC, s.id DESC LIMIT ? OFFSET ?`)
		arguments = append(arguments, fetchLimit, offset)
		query = builder.String()
	} else {
		var builder strings.Builder
		builder.WriteString(`WITH main_hits AS MATERIALIZED (
				SELECT rowid AS shot_id, 0 AS priority,
					bm25(anihonne_shots_fts, 5.0, 2.0, 2.0, 2.0, 1.0, 1.5, 2.0, 2.0) AS score
				FROM anihonne_shots_fts
				WHERE anihonne_shots_fts MATCH ?
			), hits AS (
				SELECT shot_id, priority, score FROM main_hits
				UNION ALL
				SELECT rowid, 1, bm25(anihonne_shots_pinyin_fts)
				FROM anihonne_shots_pinyin_fts
				WHERE anihonne_shots_pinyin_fts MATCH ?
					AND rowid NOT IN (SELECT shot_id FROM main_hits)
			)
			SELECT s.id, s.image_id, s.image_path, s.image_url, s.subtitle, s.created_at
			FROM hits AS h JOIN anihonne_shots AS s ON s.id = h.shot_id
			WHERE 1 = 1`)
		arguments = append(arguments, match, match)
		if len(tags) > 0 {
			builder.WriteString(tagFilter)
			for _, tagID := range tags {
				arguments = append(arguments, tagID)
			}
			arguments = append(arguments, len(tags))
		}
		builder.WriteString(` ORDER BY h.priority ASC, h.score ASC, s.created_at DESC, s.id DESC LIMIT ? OFFSET ?`)
		arguments = append(arguments, fetchLimit, offset)
		query = builder.String()
	}
	rows, err := tx.QueryContext(ctx, query, arguments...)
	if err != nil {
		return nil, fmt.Errorf("查询截图列表: %w", err)
	}
	defer rows.Close()
	result := make([]shotRow, 0, fetchLimit)
	for rows.Next() {
		var row shotRow
		if err := rows.Scan(&row.id, &row.imageID, &row.imagePath, &row.imageURL, &row.subtitle, &row.createdAt); err != nil {
			return nil, fmt.Errorf("读取截图列表: %w", err)
		}
		result = append(result, row)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历截图列表: %w", err)
	}
	return result, nil
}

// queryTagsForShots 一次查询一页截图关联的全部标签，避免逐张截图查询
// ctx 用于取消查询
// tx 是当前读事务，保证与截图分页看到同一份数据库快照
// shotIDs 是当前页截图主键，不能为空
func queryTagsForShots(ctx context.Context, tx *sql.Tx, shotIDs []int64) (map[int64][]tag, error) {
	result := make(map[int64][]tag, len(shotIDs))
	if len(shotIDs) == 0 {
		return result, nil
	}
	placeholders := strings.TrimRight(strings.Repeat("?,", len(shotIDs)), ",")
	arguments := make([]any, len(shotIDs))
	for index, shotID := range shotIDs {
		arguments[index] = shotID
	}
	rows, err := tx.QueryContext(ctx, `SELECT r.shot_id, t.id, t.type, t.label, t.usage_count
		FROM anihonne_shots_tags_rel AS r
		JOIN anihonne_tags AS t ON t.id = r.tag_id
		WHERE r.shot_id IN (`+placeholders+`)
		ORDER BY r.shot_id ASC, t.type ASC, t.usage_count DESC, t.label ASC`, arguments...)
	if err != nil {
		return nil, fmt.Errorf("查询截图关联标签: %w", err)
	}
	defer rows.Close()
	for rows.Next() {
		var shotID int64
		var item tag
		if err := rows.Scan(&shotID, &item.ID, &item.Type, &item.Label, &item.UsageCount); err != nil {
			return nil, fmt.Errorf("读取截图关联标签: %w", err)
		}
		result[shotID] = append(result[shotID], item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历截图关联标签: %w", err)
	}
	return result, nil
}

// publicImageURL 按配置决定返回图像源地址还是拼接后的可访问地址
// imagePath 是相对图像路径
// original 是数据库中可能为 NULL 的 image_url
func (a *api) publicImageURL(imagePath string, original sql.NullString) string {
	if a.cfg.ImageBaseURL == "" {
		return original.String
	}
	return a.cfg.ImageBaseURL + "/" + strings.TrimLeft(strings.ReplaceAll(imagePath, "\\", "/"), "/")
}
