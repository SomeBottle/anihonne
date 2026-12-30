package main

import (
	"fmt"
	"unicode/utf8"

	"anihonne/internal/normalize"
)

// annotation 是模型返回的标注 JSON 的原始结构
type annotation struct {
	// Emotions 是画面及字幕表现出的情绪标签
	Emotions []string `json:"emotions"`
	// Actions 是画面中可观察到的动作标签
	Actions []string `json:"actions"`
	// Tones 是字幕表达的语气和态度标签
	Tones []string `json:"tones"`
	// Objects 是画面中具有检索价值的物体标签
	Objects []string `json:"objects"`
	// Meaning 是截图整体传达的含义
	Meaning string `json:"meaning"`
	// Intents 是用户使用截图时可能具有的表达意图
	Intents []string `json:"intents"`
	// SearchQueries 是用户可能输入的自然搜索语句
	SearchQueries []string `json:"search_queries"`
}

// normalizedAnnotation 保存按入库规则处理后的标注字段
type normalizedAnnotation struct {
	// Emotions 是去重、去空并校验过的情绪标签
	Emotions []string `json:"emotions"`
	// Actions 是去重、去空并校验过的动作标签
	Actions []string `json:"actions"`
	// Tones 是去重、去空并校验过的语气标签
	Tones []string `json:"tones"`
	// Objects 是去重、去空并校验过的物体标签
	Objects []string `json:"objects"`
	// Meaning 是规范化后的整体含义
	Meaning string `json:"meaning"`
	// Intents 是去重、去空并校验过的使用意图
	Intents []string `json:"intents"`
	// SearchQueries 是去重、去空后的自然搜索语句
	SearchQueries []string `json:"search_queries"`
}

// normalizeAnnotation 校验模型输出是否遵守提示词约束，并生成可入库的规范化标注
// raw 是从模型消息中解析出的原始标注
func normalizeAnnotation(raw annotation) (normalizedAnnotation, error) {
	var result normalizedAnnotation
	var err error
	if result.Emotions, err = normalizeTagList("emotions", raw.Emotions); err != nil {
		return result, err
	}
	if result.Actions, err = normalizeTagList("actions", raw.Actions); err != nil {
		return result, err
	}
	if result.Tones, err = normalizeTagList("tones", raw.Tones); err != nil {
		return result, err
	}
	if result.Objects, err = normalizeTagList("objects", raw.Objects); err != nil {
		return result, err
	}
	if result.Intents, err = normalizeTagList("intents", raw.Intents); err != nil {
		return result, err
	}
	result.Meaning = normalize.NormalizeText(raw.Meaning)
	if utf8.RuneCountInString(result.Meaning) > 50 {
		return result, fmt.Errorf("meaning 超过 50 个字")
	}
	result.SearchQueries = normalize.NormalizeList(raw.SearchQueries)
	if len(result.SearchQueries) > 5 {
		return result, fmt.Errorf("search_queries 超过 5 条")
	}
	return result, nil
}

// normalizeTagList 对一类标签执行规范化、格式校验、去重和数量限制
// kind 是字段名，仅用于生成错误信息
// raw 是模型给出的该类原始标签
func normalizeTagList(kind string, raw []string) ([]string, error) {
	result := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		if normalize.NormalizeText(item) == "" {
			continue
		}
		label, ok := normalize.NormalizeTag(item)
		if !ok {
			return nil, fmt.Errorf("%s 中的标签不符合格式: %q", kind, item)
		}
		if _, exists := seen[label]; exists {
			continue
		}
		seen[label] = struct{}{}
		result = append(result, label)
	}
	if len(result) > 6 {
		return nil, fmt.Errorf("%s 超过 6 项", kind)
	}
	return result, nil
}
