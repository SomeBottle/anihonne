package main

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	_ "embed"
)

// promptTemplate 是发送给多模态模型的固定标注提示词
//
//go:embed prompt.txt
var promptTemplate string

// maxModelResponseBytes 限制单次模型响应的读取量，避免异常服务耗尽内存
const maxModelResponseBytes = 4 << 20

// annotationDecision 是一次模型标注的最终结果，允许被判定为不合法输入
type annotationDecision struct {
	// Rejected 表示模型明确把该截图判定为不合法输入
	Rejected bool
	// Annotation 是解析后的原始标注结构
	Annotation annotation
	// Raw 是用于写入 annotations 字段的原始 JSON 文本
	Raw string
	// Normalized 是通过校验和规范化、可以直接入库的标注
	Normalized normalizedAnnotation
	// Usage 是模型响应返回的 token 用量，未返回时为 nil
	Usage *modelUsage
}

// modelUsage 是模型服务在响应中报告的 token 用量
type modelUsage struct {
	// PromptTokens 是输入 prompt 消耗的 token 数
	PromptTokens int `json:"prompt_tokens"`
	// CompletionTokens 是模型输出消耗的 token 数
	CompletionTokens int `json:"completion_tokens"`
	// TotalTokens 是本次调用消耗的总 token 数
	TotalTokens int `json:"total_tokens"`
}

// modelClient 封装 OpenAI 兼容的多模态 Chat Completions 调用
type modelClient struct {
	// db 用于读取提示词需要携带的已有标签，没有数据库时为 nil
	db *sql.DB
	// endpoint 是完整的 Chat Completions 地址
	endpoint string
	// modelID 是请求体中的模型名称
	modelID string
	// headers 是包含鉴权信息的最终 HTTP 请求头
	headers http.Header
	// extraBody 是用户通过环境变量或参数附加的请求体字段
	extraBody map[string]any
	// temperature 是可选采样温度
	temperature *float64
	// maxOutputTokens 是可选的最大输出 token 数
	maxOutputTokens *int
	// maxRetries 是失败后额外重试的次数
	maxRetries int
	// promptMaxTags 是提示词中每类已有标签最多携带的数量
	promptMaxTags int
	// requestDelayMin 是相邻模型请求开始时间之间随机等待时间的下限
	requestDelayMin time.Duration
	// requestDelayMax 是相邻模型请求开始时间之间随机等待时间的上限
	requestDelayMax time.Duration
	// requestMu 保护请求开始时间预约和随机数生成器
	requestMu sync.Mutex
	// lastRequestAt 是最近一次预约的模型请求开始时间
	lastRequestAt time.Time
	// requestRNG 为模型请求间隔生成随机抖动
	requestRNG *rand.Rand
	// httpClient 是实际发送请求的客户端
	httpClient *http.Client
}

// newModelClient 根据 catalog 配置创建模型客户端，同时在构造阶段校验 JSON 扩展参数
// cfg 是已经通过基础校验的完整配置
// db 用于在每次标注前读取使用频率最高的已有标签，可为 nil
func newModelClient(cfg *config, db *sql.DB) (*modelClient, error) {
	headers, err := parseHeaders(cfg.Model.HeadersJSON)
	if err != nil {
		return nil, err
	}
	extra, err := parseExtraBody(cfg.Model.ExtraBodyJSON)
	if err != nil {
		return nil, err
	}
	base := strings.TrimRight(strings.TrimSpace(cfg.Model.BaseURL), "/")
	endpoint := base + "/chat/completions"
	if strings.HasSuffix(base, "/chat/completions") {
		endpoint = base
	}
	header := make(http.Header, len(headers)+2)
	header.Set("Content-Type", "application/json")
	if cfg.Model.APIKey != "" {
		header.Set("Authorization", "Bearer "+cfg.Model.APIKey)
	}
	for key, value := range headers {
		header.Set(key, value)
	}
	client := &modelClient{
		db:              db,
		endpoint:        endpoint,
		modelID:         cfg.Model.ModelID,
		headers:         header,
		extraBody:       extra,
		maxRetries:      cfg.Model.MaxRetries,
		promptMaxTags:   cfg.Model.PromptMaxTagsPerType,
		requestDelayMin: time.Duration(cfg.Model.RequestDelayMin * float64(time.Second)),
		requestDelayMax: time.Duration(cfg.Model.RequestDelayMax * float64(time.Second)),
		requestRNG:      rand.New(rand.NewSource(time.Now().UnixNano())),
		httpClient:      &http.Client{Timeout: cfg.modelTimeout()},
	}
	if cfg.Model.Temperature.set {
		value := cfg.Model.Temperature.value
		client.temperature = &value
	}
	if cfg.Model.MaxOutputTokens.set {
		value := cfg.Model.MaxOutputTokens.value
		client.maxOutputTokens = &value
	}
	return client, nil
}

// waitRequestInterval 按配置随机等待到下一个允许的模型请求开始时间，并预约该时间
// ctx 用于在等待间隔期间响应取消信号
func (m *modelClient) waitRequestInterval(ctx context.Context) error {
	if m.requestDelayMax <= 0 {
		return nil
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	m.requestMu.Lock()
	delay := m.requestDelayMin
	if m.requestDelayMax > m.requestDelayMin {
		delay += time.Duration(m.requestRNG.Int63n(int64(m.requestDelayMax-m.requestDelayMin) + 1))
	}
	scheduled := time.Now()
	if !m.lastRequestAt.IsZero() {
		if next := m.lastRequestAt.Add(delay); next.After(scheduled) {
			scheduled = next
		}
	}
	m.lastRequestAt = scheduled
	m.requestMu.Unlock()

	wait := time.Until(scheduled)
	if wait <= 0 {
		return nil
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// annotate 调用模型标注一张预处理后的 JPEG 图像，可重试错误会按配置退避重试
// ctx 用于取消正在等待或执行的模型请求
// imageJPEG 是已经缩放到短边上限并压缩过的 JPEG 数据
// subtitle 是截图的原始字幕，会作为末尾数据填入提示词
func (m *modelClient) annotate(ctx context.Context, imageJPEG []byte, subtitle string) (annotationDecision, error) {
	var lastErr error
	for attempt := 0; attempt <= m.maxRetries; attempt++ {
		decision, retryAfter, retryable, err := m.annotateOnce(ctx, imageJPEG, subtitle)
		if err == nil {
			return decision, nil
		}
		lastErr = err
		if !retryable || attempt == m.maxRetries || ctx.Err() != nil {
			break
		}
		wait := modelBackoff(attempt)
		if retryAfter > wait {
			wait = retryAfter
		}
		log.Printf("模型标注失败，第 %d 次重试将在 %s 后进行: %v", attempt+1, wait.Round(time.Millisecond), err)
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return annotationDecision{}, ctx.Err()
		case <-timer.C:
		}
	}
	if lastErr == nil {
		lastErr = fmt.Errorf("未知错误")
	}
	return annotationDecision{}, fmt.Errorf("模型标注失败: %w", lastErr)
}

// annotateOnce 发出一次模型请求并解析响应
// ctx 用于取消 HTTP 请求
// imageJPEG 是预处理后的 JPEG 数据
// subtitle 是原始字幕
// 返回值依次为标注结果、服务端建议的等待时间、错误是否可重试、错误本身
func (m *modelClient) annotateOnce(ctx context.Context, imageJPEG []byte, subtitle string) (annotationDecision, time.Duration, bool, error) {
	prompt, err := m.buildPrompt(ctx, subtitle)
	if err != nil {
		return annotationDecision{}, 0, false, err
	}
	body := make(map[string]any, len(m.extraBody)+5)
	for key, value := range m.extraBody {
		body[key] = value
	}
	messages := []map[string]any{
		{
			"role": "user",
			"content": []map[string]any{
				{"type": "text", "text": prompt},
				{
					"type": "image_url",
					"image_url": map[string]any{
						"url": "data:image/jpeg;base64," + base64.StdEncoding.EncodeToString(imageJPEG),
					},
				},
			},
		},
	}
	body["model"] = m.modelID
	body["messages"] = messages
	if m.temperature != nil {
		body["temperature"] = *m.temperature
	}
	if m.maxOutputTokens != nil {
		body["max_tokens"] = *m.maxOutputTokens
	}
	payload, err := json.Marshal(body)
	if err != nil {
		return annotationDecision{}, 0, false, fmt.Errorf("编码模型请求: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, m.endpoint, bytes.NewReader(payload))
	if err != nil {
		return annotationDecision{}, 0, false, fmt.Errorf("创建模型请求: %w", err)
	}
	for key, values := range m.headers {
		for _, value := range values {
			req.Header.Add(key, value)
		}
	}
	if err := m.waitRequestInterval(ctx); err != nil {
		return annotationDecision{}, 0, false, fmt.Errorf("等待模型请求间隔: %w", err)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return annotationDecision{}, 0, ctx.Err() == nil, fmt.Errorf("请求模型 API: %w", err)
	}
	defer resp.Body.Close()
	responseBody, err := io.ReadAll(io.LimitReader(resp.Body, maxModelResponseBytes+1))
	if err != nil {
		return annotationDecision{}, 0, ctx.Err() == nil, fmt.Errorf("读取模型响应: %w", err)
	}
	if len(responseBody) > maxModelResponseBytes {
		return annotationDecision{}, 0, false, fmt.Errorf("模型响应超过 %d 字节", maxModelResponseBytes)
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		if looksLikeRejectionResponse(resp.StatusCode, responseBody) {
			return annotationDecision{Rejected: true}, 0, false, nil
		}
		retryAfter := parseRetryAfter(resp.Header.Get("Retry-After"), time.Now())
		retryable := resp.StatusCode == http.StatusRequestTimeout || resp.StatusCode == http.StatusTooManyRequests ||
			resp.StatusCode >= 500
		return annotationDecision{}, retryAfter, retryable, fmt.Errorf("模型 API 返回 HTTP %d: %s", resp.StatusCode, responseErrorText(responseBody))
	}
	decision, err := parseModelResponse(responseBody)
	if err != nil {
		return annotationDecision{}, 0, true, err
	}
	return decision, 0, false, nil
}

// buildPrompt 读取已有标签并填充提示词，把易变内容放在模板末尾以利于前缀缓存
// ctx 用于取消标签查询
// subtitle 是原始字幕，必须最后替换，避免字幕中的占位符被再次展开
func (m *modelClient) buildPrompt(ctx context.Context, subtitle string) (string, error) {
	prompt := promptTemplate
	tagPlaceholders := []struct {
		kind        string
		placeholder string
	}{
		{"emotions", "{{emotions_tags}}"},
		{"actions", "{{actions_tags}}"},
		{"tones", "{{tones_tags}}"},
	}
	for _, item := range tagPlaceholders {
		labels, err := m.topTags(ctx, item.kind, m.promptMaxTags)
		if err != nil {
			return "", err
		}
		value := "（暂无）"
		if len(labels) > 0 {
			value = strings.Join(labels, ", ")
		}
		prompt = strings.ReplaceAll(prompt, item.placeholder, value)
	}
	prompt = strings.ReplaceAll(prompt, "{{subtitle}}", subtitle)
	return prompt, nil
}

// topTags 查询某个标签类型中使用频率最高的前 limit 个标签
// ctx 用于取消查询
// kind 是 emotions、actions 或 tones
// limit 是最大返回数量，0 表示不查询
func (m *modelClient) topTags(ctx context.Context, kind string, limit int) ([]string, error) {
	if limit <= 0 {
		return nil, nil
	}
	if m.db == nil {
		return nil, nil
	}
	rows, err := m.db.QueryContext(ctx, `SELECT label
		FROM anihonne_tags
		WHERE type = ? AND usage_count > 0
		ORDER BY usage_count DESC, label ASC
		LIMIT ?`, kind, limit)
	if err != nil {
		return nil, fmt.Errorf("查询已有 %s 标签: %w", kind, err)
	}
	defer rows.Close()
	labels := make([]string, 0, 16)
	for rows.Next() {
		var label string
		if err := rows.Scan(&label); err != nil {
			return nil, fmt.Errorf("读取已有标签: %w", err)
		}
		labels = append(labels, label)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("遍历已有标签: %w", err)
	}
	return labels, nil
}

// modelResponse 只声明解析 Chat Completions 响应所需的字段
type modelResponse struct {
	// Choices 是服务端返回的候选回复
	Choices []struct {
		// Message 是当前候选的消息体
		Message struct {
			// Content 可能是字符串、内容片段数组或直接给出的 JSON 对象
			Content json.RawMessage `json:"content"`
			// Refusal 是部分模型单独返回的拒答说明
			Refusal string `json:"refusal"`
		} `json:"message"`
		// FinishReason 是停止原因，content_filter 表示内容审核拒绝
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	// Error 是部分兼容服务在 200 响应中返回的错误对象
	Error *struct {
		// Message 是错误描述
		Message string `json:"message"`
	} `json:"error"`
	// Usage 是服务端返回的 token 用量
	Usage *modelUsage `json:"usage"`
}

// parseModelResponse 从 Chat Completions 响应中提取标注并校验格式
// payload 是 HTTP 响应体的完整字节
func parseModelResponse(payload []byte) (annotationDecision, error) {
	var response modelResponse
	if err := json.Unmarshal(payload, &response); err != nil {
		return annotationDecision{}, fmt.Errorf("解析模型响应 JSON: %w", err)
	}
	if response.Error != nil {
		return annotationDecision{}, fmt.Errorf("模型服务返回错误: %s", response.Error.Message)
	}
	if len(response.Choices) == 0 {
		return annotationDecision{}, fmt.Errorf("模型响应缺少 choices")
	}
	choice := response.Choices[0]
	if choice.FinishReason == "content_filter" {
		return annotationDecision{Rejected: true, Usage: response.Usage}, nil
	}
	contentText, contentJSON, err := extractMessageContent(choice.Message.Content)
	if err != nil {
		return annotationDecision{}, err
	}
	if strings.TrimSpace(contentText) == "" && strings.TrimSpace(choice.Message.Refusal) != "" {
		return annotationDecision{Rejected: true, Usage: response.Usage}, nil
	}
	if strings.EqualFold(strings.TrimSpace(contentText), "REJECTED") && contentJSON == nil {
		return annotationDecision{Rejected: true, Usage: response.Usage}, nil
	}
	if contentJSON == nil {
		contentJSON = []byte(strings.TrimSpace(contentText))
	}
	trimmed := bytes.TrimSpace(contentJSON)
	if len(trimmed) == 0 {
		return annotationDecision{}, fmt.Errorf("模型返回了空内容")
	}
	if trimmed[0] != '{' {
		return annotationDecision{}, fmt.Errorf("模型返回内容不是标注 JSON 对象")
	}
	var parsed annotation
	decoder := json.NewDecoder(bytes.NewReader(trimmed))
	if err := decoder.Decode(&parsed); err != nil {
		return annotationDecision{}, fmt.Errorf("解析标注 JSON: %w", err)
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return annotationDecision{}, fmt.Errorf("标注 JSON 后存在多余内容")
	}
	normalized, err := normalizeAnnotation(parsed)
	if err != nil {
		return annotationDecision{}, fmt.Errorf("校验标注结果: %w", err)
	}
	return annotationDecision{
		Annotation: parsed,
		Raw:        string(trimmed),
		Normalized: normalized,
		Usage:      response.Usage,
	}, nil
}

// extractMessageContent 兼容字符串、内容片段数组以及直接 JSON 对象三种 content 形式
// raw 是响应消息中的 content 字段
// 返回值依次为可展示文本、可直接解析的标注 JSON 字节、解析错误
func extractMessageContent(raw json.RawMessage) (string, []byte, error) {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 || bytes.Equal(trimmed, []byte("null")) {
		return "", nil, nil
	}
	switch trimmed[0] {
	case '"':
		var text string
		if err := json.Unmarshal(trimmed, &text); err != nil {
			return "", nil, fmt.Errorf("解析模型 content 字符串: %w", err)
		}
		return text, nil, nil
	case '{':
		return string(trimmed), trimmed, nil
	case '[':
		var parts []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		}
		if err := json.Unmarshal(trimmed, &parts); err != nil {
			return "", nil, fmt.Errorf("解析模型 content 片段: %w", err)
		}
		var builder strings.Builder
		for _, part := range parts {
			builder.WriteString(part.Text)
		}
		return builder.String(), nil, nil
	default:
		return "", nil, fmt.Errorf("不支持的模型 content 类型")
	}
}

// looksLikeRejectionResponse 判断非 2xx 响应是否由内容审核拒绝引起
// status 是 HTTP 状态码
// body 是响应体
func looksLikeRejectionResponse(status int, body []byte) bool {
	if status != http.StatusBadRequest && status != http.StatusForbidden && status != http.StatusUnprocessableEntity {
		return false
	}
	text := strings.ToLower(string(body))
	for _, keyword := range []string{
		"content_policy", "content policy", "content_filter", "content filter",
		"moderation", "safety", "data_inspection_failed", "inappropriate content",
	} {
		if strings.Contains(text, keyword) {
			return true
		}
	}
	return false
}

// responseErrorText 从错误响应中提取简短可读的信息
// body 是模型服务返回的原始响应体
func responseErrorText(body []byte) string {
	var parsed struct {
		Error struct {
			Message string `json:"message"`
			Code    any    `json:"code"`
			Type    any    `json:"type"`
		} `json:"error"`
		Message string `json:"message"`
	}
	if json.Unmarshal(body, &parsed) == nil {
		if parsed.Error.Message != "" {
			return parsed.Error.Message
		}
		if parsed.Message != "" {
			return parsed.Message
		}
	}
	text := strings.Join(strings.Fields(string(body)), " ")
	if text == "" {
		return "空响应"
	}
	runes := []rune(text)
	if len(runes) > 300 {
		text = string(runes[:300]) + "…"
	}
	return text
}

// parseRetryAfter 解析秒数或 HTTP 日期形式的 Retry-After 响应头
// value 是响应头原始值
// now 是解析 HTTP 日期时的基准时间
func parseRetryAfter(value string, now time.Time) time.Duration {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0
	}
	if seconds, err := strconv.ParseFloat(value, 64); err == nil {
		if seconds <= 0 {
			return 0
		}
		return time.Duration(seconds * float64(time.Second))
	}
	if at, err := http.ParseTime(value); err == nil {
		if wait := at.Sub(now); wait > 0 {
			return wait
		}
	}
	return 0
}

// modelBackoff 返回第 attempt 次重试前的指数退避时间，最长 8 秒
// attempt 是从 0 开始的失败次数
func modelBackoff(attempt int) time.Duration {
	wait := 500 * time.Millisecond
	for i := 0; i < attempt && wait < 8*time.Second; i++ {
		wait *= 2
	}
	if wait > 8*time.Second {
		return 8 * time.Second
	}
	return wait
}
