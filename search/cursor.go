package main

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"io"
	"math"
)

// errInvalidCursor 表示查询参数中的 cursor 无法解码或字段不合法
var errInvalidCursor = errors.New("cursor 无效")

// queryCursor 是 /v1/query 游标中记录的上一页最后一条结果排序字段
type queryCursor struct {
	// Priority 是上一页最后一条结果的匹配优先级
	Priority int `json:"p"`
	// Score 是上一页最后一条结果的 BM25 分数
	Score float64 `json:"s"`
	// CreatedAt 是上一页最后一条结果的创建时间
	CreatedAt int64 `json:"t"`
	// ID 是上一页最后一条结果的截图主键
	ID int64 `json:"id"`
}

// tagCursor 是 /v1/tags 游标中记录的上一页最后一条结果排序字段
type tagCursor struct {
	// MatchRank 是上一页最后一条标签的匹配等级：0 完全匹配，1 前缀匹配，2 包含匹配，仅 q 非空时有效
	MatchRank int `json:"m,omitempty"`
	// UsageCount 是上一页最后一条标签的使用次数
	UsageCount int64 `json:"u"`
	// Type 是上一页最后一条标签的类型
	Type string `json:"type"`
	// Label 是上一页最后一条标签的文本
	Label string `json:"label"`
}

// encodeCursor 把游标结构稳定序列化为 JSON 后编码为 URL 安全的 Base64
// value 是待编码的查询或标签游标结构
func encodeCursor(value any) (string, error) {
	encoded, err := json.Marshal(value)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

// decodeCursor 解码游标并拒绝未知字段和多余 JSON 内容
// raw 是客户端传入的游标字符串
// target 是接收游标内容的结构指针
func decodeCursor(raw string, target any) error {
	encoded, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return errInvalidCursor
	}
	decoder := json.NewDecoder(bytes.NewReader(encoded))
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(target); err != nil {
		return errInvalidCursor
	}
	var extra any
	if err := decoder.Decode(&extra); err != io.EOF {
		return errInvalidCursor
	}
	return nil
}

// decodeQueryCursor 解码并校验 /v1/query 游标
// raw 是客户端传入的游标字符串
func decodeQueryCursor(raw string) (*queryCursor, error) {
	var result queryCursor
	if err := decodeCursor(raw, &result); err != nil {
		return nil, err
	}
	if result.Priority < 0 || result.Priority > 3 ||
		math.IsNaN(result.Score) || math.IsInf(result.Score, 0) ||
		result.ID <= 0 {
		return nil, errInvalidCursor
	}
	return &result, nil
}

// decodeTagCursor 解码并校验 /v1/tags 游标
// raw 是客户端传入的游标字符串
func decodeTagCursor(raw string) (*tagCursor, error) {
	var result tagCursor
	if err := decodeCursor(raw, &result); err != nil {
		return nil, err
	}
	if result.MatchRank < 0 || result.MatchRank > 2 ||
		result.UsageCount < 0 || result.Type == "" || result.Label == "" {
		return nil, errInvalidCursor
	}
	return &result, nil
}
