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
	// mainShotBM25 是主索引 BM25 的字段权重，顺序依次为 subtitle、emotions、actions、tones、objects、meaning、intents、search_queries
	mainShotBM25 = `bm25(
		anihonne_shots_fts,
		5.0, 2.0, 2.0, 2.0,
		1.0, 1.5, 2.0, 2.0
	)`
	// pinyinShotBM25 是拼音索引的默认 BM25 分数，该表只有一个 subtitle 字段
	pinyinShotBM25 = `bm25(anihonne_shots_pinyin_fts)`
)

var (
	// errInvalidSearchQuery 表示全文查询表达式无法解析，调用方应把它作为请求错误处理
	errInvalidSearchQuery = errors.New("查询表达式不合法")
)

// queryRequest 是 POST /v1/query 的 JSON 表单
type queryRequest struct {
	// Q 是用户输入的查询文本，可为空
	Q string `json:"q"`
	// Filters 是可选的筛选条件
	Filters *queryFilters `json:"filters"`
	// Cursor 是可选的上页游标，nil 表示从第一页开始
	Cursor *string `json:"cursor"`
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
	// Cursor 是已解码并校验的上一页游标，nil 表示第一页
	Cursor *queryCursor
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
	Pagination queryPagination `json:"pagination"`
}

// queryPagination 是 /v1/query 的分页信息
type queryPagination struct {
	// Cursor 是下一页游标，没有下一页时为 nil
	Cursor *string `json:"cursor"`
	// HasMore 表示后面是否还有下一页
	HasMore bool `json:"has_more"`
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
	// priority 是命中的最高匹配优先级，q 为空时为 0
	priority int
	// score 是最高优先级对应的 BM25 分数，q 为空时为 0
	score float64
}

// fullTextExpressions 保存一次非空查询需要的三种基础 MATCH 表达式
type fullTextExpressions struct {
	// phraseMatch 是规范化后的 q 直接加双引号并转义内部双引号得到的完整短语查询
	phraseMatch string
	// jiebaMatch 是 jieba_query(q) 生成的词组匹配表达式
	jiebaMatch string
	// simpleMatch 是 simple_query(q) 生成的逐字匹配表达式，也用于拼音索引
	simpleMatch string
	// usePinyin 表示查询包含 ASCII 字母，需要额外查询拼音索引表
	usePinyin bool
}

// fullTextTier 是单个匹配级别对应的索引表、优先级和 MATCH 表达式
type fullTextTier struct {
	// priority 是设计文档约定的匹配优先级，数值越小优先级越高
	priority int
	// expression 是传给 FTS5 MATCH 的表达式
	expression string
	// pinyinIndex 表示是否查询拼音索引表；false 表示查询主索引表
	pinyinIndex bool
}

// tiers 按 priority 升序生成匹配级别，并跳过与更高优先级表达式完全相同的主索引查询
func (e fullTextExpressions) tiers() []fullTextTier {
	tiers := make([]fullTextTier, 0, 4)
	// priority 0 是完整短语匹配，始终最先执行
	if e.phraseMatch != "" {
		tiers = append(tiers, fullTextTier{priority: 0, expression: e.phraseMatch})
	}
	// jieba 表达式与完整短语相同时跳过，避免同表重复扫描
	if e.jiebaMatch != "" && e.jiebaMatch != e.phraseMatch {
		tiers = append(tiers, fullTextTier{priority: 1, expression: e.jiebaMatch})
	}
	// simple 表达式已被更高优先级主索引查询覆盖时不再追加
	if e.simpleMatch != "" && e.simpleMatch != e.phraseMatch && e.simpleMatch != e.jiebaMatch {
		tiers = append(tiers, fullTextTier{priority: 2, expression: e.simpleMatch})
	}
	// 只有查询可能出现拼音扩展时才扫描拼音索引
	if e.usePinyin && e.simpleMatch != "" {
		tiers = append(tiers, fullTextTier{priority: 3, expression: e.simpleMatch, pinyinIndex: true})
	}
	return tiers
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
	if request.Cursor != nil {
		if raw := strings.TrimSpace(*request.Cursor); raw != "" {
			cursor, err := decodeQueryCursor(raw)
			if err != nil {
				return result, err
			}
			result.Cursor = cursor
		}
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
	result := queryData{Items: []queryItem{}, Pagination: queryPagination{}}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return result, fmt.Errorf("开始查询事务: %w", err)
	}
	defer tx.Rollback()

	var expressions *fullTextExpressions
	if params.Q != "" {
		built, err := buildFullTextExpressions(ctx, tx, params.Q)
		if err != nil {
			return result, err
		}
		expressions = &built
	}

	limit := a.cfg.QueryPaginationLimit
	var rows []shotRow
	if expressions == nil {
		rows, err = queryShotPage(ctx, tx, nil, params.Tags, params.Cursor, int64(limit)+1)
		if err != nil {
			return result, classifyQueryError(err)
		}
	} else {
		tiers := expressions.tiers()
		if len(tiers) == 0 {
			return result, nil
		}
		// 先只查优先级 0，当前页不足 limit+1 条时再逐档加入后续档位
		// 低优先级结果不会排在高优先级结果之前，因此逐档尝试当前页与一次查询所有档位等价
		prefix := 1
		for {
			rows, err = queryShotPage(ctx, tx, tiers[:prefix], params.Tags, params.Cursor, int64(limit)+1)
			if err != nil {
				return result, classifyQueryError(err)
			}
			if len(rows) > limit || prefix == len(tiers) {
				break
			}
			prefix++
		}
	}
	if len(rows) > limit {
		last := rows[limit-1]
		next, err := encodeCursor(queryCursor{
			Priority:  last.priority,
			Score:     last.score,
			CreatedAt: last.createdAt,
			ID:        last.id,
		})
		if err != nil {
			return result, fmt.Errorf("编码下一页游标: %w", err)
		}
		result.Pagination.Cursor = &next
		result.Pagination.HasMore = true
		rows = rows[:limit]
	}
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

// buildFullTextExpressions 构造完整短语、jieba 词组和 simple 逐字三种查询的基础 MATCH 表达式
// ctx 用于取消查询
// tx 是当前读事务
// q 是已经规范化的非空用户查询
func buildFullTextExpressions(ctx context.Context, tx *sql.Tx, q string) (fullTextExpressions, error) {
	result := fullTextExpressions{
		phraseMatch: `"` + strings.ReplaceAll(q, `"`, `""`) + `"`,
	}
	// simple 扩展只在查询包含 ASCII 字母时生成拼音扩展，纯中文查询无需扫描拼音索引
	for _, r := range q {
		if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
			result.usePinyin = true
			break
		}
	}
	var err error
	if result.jiebaMatch, err = buildMatchExpression(ctx, tx, q, true); err != nil {
		return result, err
	}
	if result.simpleMatch, err = buildMatchExpression(ctx, tx, q, false); err != nil {
		return result, err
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

// queryShotPage 根据是否存在全文条件选择普通倒序查询或按给定档位执行 FTS5 分级查询
// ctx 用于取消查询
// tx 是当前读事务
// tiers 为 nil 表示绕过全文索引，非 nil 时只执行这些匹配档位的查询
// tags 是必须同时命中的标签 ID
// cursor 是上一页最后一条结果的排序字段，nil 表示第一页
// fetchLimit 是 LIMIT 参数，调用方额外加一以判断 has_more
func queryShotPage(ctx context.Context, tx *sql.Tx, tiers []fullTextTier, tags []int64, cursor *queryCursor, fetchLimit int64) ([]shotRow, error) {
	arguments := make([]any, 0, 8+len(tags))
	var query string
	tagPlaceholders := ""
	tagFilter := ""
	if len(tags) > 0 {
		tagPlaceholders = strings.TrimRight(strings.Repeat("?,", len(tags)), ",")
		tagFilter = ` AND s.id IN (
			SELECT r.shot_id FROM anihonne_shots_tags_rel AS r
			WHERE r.tag_id IN (` + tagPlaceholders + `)
			GROUP BY r.shot_id
			HAVING COUNT(*) = ?
		)`
	}
	if tiers == nil {
		var builder strings.Builder
		builder.WriteString(`SELECT s.id, s.image_id, s.image_path, s.image_url, s.subtitle, s.created_at, 0 AS priority, 0.0 AS score
			FROM anihonne_shots AS s WHERE 1 = 1`)
		if len(tags) > 0 {
			builder.WriteString(tagFilter)
			for _, tagID := range tags {
				arguments = append(arguments, tagID)
			}
			arguments = append(arguments, len(tags))
		}
		if cursor != nil {
			builder.WriteString(` AND (s.created_at < ? OR (s.created_at = ? AND s.id < ?))`)
			arguments = append(arguments, cursor.CreatedAt, cursor.CreatedAt, cursor.ID)
		}
		builder.WriteString(` ORDER BY s.created_at DESC, s.id DESC LIMIT ?`)
		arguments = append(arguments, fetchLimit)
		query = builder.String()
	} else {
		if len(tiers) == 0 {
			return []shotRow{}, nil
		}
		var builder strings.Builder
		// 先把标签交集物化为 tagged_shots，再在每个 FTS 档位中按 rowid 过滤
		// 未命中标签的候选不会进入 UNION、分组去重和最终排序
		if len(tags) > 0 {
			builder.WriteString(`WITH tagged_shots AS MATERIALIZED (
				SELECT r.shot_id FROM anihonne_shots_tags_rel AS r
				WHERE r.tag_id IN (` + tagPlaceholders + `)
				GROUP BY r.shot_id
				HAVING COUNT(*) = ?
			), `)
			for _, tagID := range tags {
				arguments = append(arguments, tagID)
			}
			arguments = append(arguments, len(tags))
		} else {
			builder.WriteString(`WITH `)
		}
		builder.WriteString(`hits AS MATERIALIZED (`)
		for index, tier := range tiers {
			if index > 0 {
				builder.WriteString(` UNION ALL `)
			}
			if tier.pinyinIndex {
				builder.WriteString(fmt.Sprintf(`SELECT rowid AS shot_id, %d AS priority, %s AS score
					FROM anihonne_shots_pinyin_fts WHERE anihonne_shots_pinyin_fts MATCH ?`,
					tier.priority, pinyinShotBM25))
			} else {
				builder.WriteString(fmt.Sprintf(`SELECT rowid AS shot_id, %d AS priority, %s AS score
					FROM anihonne_shots_fts WHERE anihonne_shots_fts MATCH ?`,
					tier.priority, mainShotBM25))
			}
			if len(tags) > 0 {
				builder.WriteString(` AND rowid IN (SELECT shot_id FROM tagged_shots)`)
			}
			arguments = append(arguments, tier.expression)
		}
		builder.WriteString(`)`)
		if len(tiers) == 1 {
			// 单档 FTS5 MATCH 对同一截图只会返回一行，不存在跨档重复
			// 直接排序取当前页，不用 ROW_NUMBER 窗口去重和 ranked_hits 中间结果
			builder.WriteString(`
				SELECT s.id, s.image_id, s.image_path, s.image_url, s.subtitle, s.created_at, h.priority, h.score
				FROM hits AS h JOIN anihonne_shots AS s ON s.id = h.shot_id
				WHERE 1 = 1`)
		} else {
			// 同一张截图可能命中多个档位，按 shot_id 分组后取最小的 priority，只保留优先级最高的命中
			// SQLite 只有一个 MIN 聚合时，未参与聚合的 score 会取最小值所在行的值，也就是最高优先级档的分数
			builder.WriteString(`,
				ranked_hits AS MATERIALIZED (
					SELECT shot_id, MIN(priority) AS priority, score
					FROM hits
					GROUP BY shot_id
				)
				SELECT s.id, s.image_id, s.image_path, s.image_url, s.subtitle, s.created_at, h.priority, h.score
				FROM ranked_hits AS h JOIN anihonne_shots AS s ON s.id = h.shot_id
				WHERE 1 = 1`)
		}
		if cursor != nil {
			builder.WriteString(` AND (
				h.priority > ?
				OR (h.priority = ? AND h.score > ?)
				OR (h.priority = ? AND h.score = ? AND s.created_at < ?)
				OR (h.priority = ? AND h.score = ? AND s.created_at = ? AND s.id < ?)
			)`)
			arguments = append(arguments,
				cursor.Priority,
				cursor.Priority, cursor.Score,
				cursor.Priority, cursor.Score, cursor.CreatedAt,
				cursor.Priority, cursor.Score, cursor.CreatedAt, cursor.ID,
			)
		}
		builder.WriteString(` ORDER BY h.priority ASC, h.score ASC, s.created_at DESC, s.id DESC LIMIT ?`)
		arguments = append(arguments, fetchLimit)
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
		if err := rows.Scan(&row.id, &row.imageID, &row.imagePath, &row.imageURL, &row.subtitle, &row.createdAt, &row.priority, &row.score); err != nil {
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
