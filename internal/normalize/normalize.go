// Package normalize 提供 catalog 与 search 共用的文本规范化逻辑
// 两端使用完全相同的规则才能保证入库内容与查询表达式可以匹配
package normalize

import (
	"strings"
	"sync"
	"unicode"
	"unicode/utf8"

	"github.com/longbridgeapp/opencc"
	"golang.org/x/text/unicode/norm"
)

var (
	// converterOnce 保证 OpenCC 字典只加载一次
	converterOnce sync.Once
	// converter 负责将繁体中文转换为简体中文
	converter *opencc.OpenCC
	// converterErr 记录字典初始化错误；内嵌字典正常情况下不会出错
	converterErr error
	// converterMu 保护字典查询，避免共享转换器在并发标注时发生数据竞争
	converterMu sync.Mutex
)

// initConverter 延迟初始化 t2s 转换器，避免包导入时读取大字典
func initConverter() {
	converterOnce.Do(func() {
		converter, converterErr = opencc.New("t2s")
	})
}

// NormalizeText 对普通文本执行 NFKC、繁体转简体、去首尾空白和英文小写化
// text 是待规范化的文本，颜文字、emoji 和句内标点会保留
func NormalizeText(text string) string {
	initConverter()
	if converterErr != nil {
		// 内嵌字典不可用时仍然保留输入，避免让整个服务因为非用户数据而崩溃
		return strings.ToLower(strings.TrimSpace(norm.NFKC.String(text)))
	}
	text = norm.NFKC.String(text)
	converterMu.Lock()
	converted, err := converter.Convert(text)
	converterMu.Unlock()
	if err == nil {
		text = converted
	}
	return strings.ToLower(strings.TrimSpace(text))
}

// NormalizeList 规范化列表中的每个元素、移除空项并按规范化后的值去重
// items 是模型返回的原始字符串列表；返回值保持首次出现的顺序且永不为 nil
func NormalizeList(items []string) []string {
	result := make([]string, 0, len(items))
	seen := make(map[string]struct{}, len(items))
	for _, item := range items {
		item = NormalizeText(item)
		if item == "" {
			continue
		}
		if _, ok := seen[item]; ok {
			continue
		}
		seen[item] = struct{}{}
		result = append(result, item)
	}
	return result
}

// JoinList 用 simple 分词器能够稳定处理的分隔符拼接规范化后的列表
// items 是原始列表；返回拼接文本，空列表返回空字符串
func JoinList(items []string) string {
	return strings.Join(NormalizeList(items), " | ")
}

// NormalizeTag 规范化并校验一个标签，返回规范化标签及是否合法
// raw 是由模型给出、尚未处理的单个标签
func NormalizeTag(raw string) (string, bool) {
	label := NormalizeText(raw)
	if !utf8.ValidString(label) {
		return "", false
	}
	length := utf8.RuneCountInString(label)
	if length < 1 || length > 20 {
		return "", false
	}
	allHan := true
	for _, r := range label {
		if !unicode.Is(unicode.Han, r) {
			allHan = false
			break
		}
	}
	if allHan {
		return label, true
	}
	// 中文标签不允许夹杂英文或符号；英文标签只允许用单个半角空格分词
	for _, r := range label {
		if unicode.Is(unicode.Han, r) {
			return "", false
		}
	}
	for _, word := range strings.Split(label, " ") {
		if word == "" {
			return "", false
		}
		for _, r := range word {
			if unicode.Is(unicode.Latin, r) || unicode.IsDigit(r) {
				continue
			}
			return "", false
		}
	}
	return label, true
}
