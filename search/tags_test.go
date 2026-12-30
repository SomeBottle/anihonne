package main

import (
	"database/sql"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
)

// insertTagForTest 直接插入一条指定使用次数的标签，用于测试排序而不准备大量截图
// t 是当前测试
// db 是 fixture.writer
// kind、label 和 usage 分别是标签类型、文本和统计值
func insertTagForTest(t *testing.T, db *sql.DB, kind, label string, usage int) {
	t.Helper()
	if _, err := db.Exec(`INSERT INTO anihonne_tags (type, label, usage_count) VALUES (?, ?, ?)`, kind, label, usage); err != nil {
		t.Fatalf("插入标签 %s/%s: %v", kind, label, err)
	}
}

// tagLabels 返回标签列表中按顺序排列的 label 文本
// items 是响应中的标签切片
func tagLabels(items []tag) []string {
	result := make([]string, len(items))
	for index, item := range items {
		result[index] = item.Label
	}
	return result
}

// TestTagsOrderingAndPagination 验证 q 为空时按使用频率排序、类型过滤、0 使用量过滤与分页
func TestTagsOrderingAndPagination(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertTagForTest(t, fixture.writer, "emotions", "疲惫", 5)
	insertTagForTest(t, fixture.writer, "actions", "微笑", 5)
	insertTagForTest(t, fixture.writer, "emotions", "开心", 10)
	insertTagForTest(t, fixture.writer, "tones", "轻松", 5)
	insertTagForTest(t, fixture.writer, "objects", "桌子", 1)
	insertTagForTest(t, fixture.writer, "emotions", "零用", 0)

	recorder := doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/tags?t=emotions&t=actions&t=emotions", "", "192.0.2.10:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("标签查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	msg, data := decodeTagsResponse(t, recorder)
	if msg != "OK" {
		t.Fatalf("msg = %q", msg)
	}
	if got := strings.Join(tagLabels(data.Items), ","); got != "开心,微笑,疲惫" {
		t.Fatalf("标签排序 = %s，期望 开心,微笑,疲惫", got)
	}
	if data.Pagination.HasMore || data.Pagination.Cursor != nil {
		t.Fatalf("标签分页 = %+v", data.Pagination)
	}
	if data.Items[0].ID == 0 || data.Items[0].UsageCount != 10 || data.Items[0].Type != "emotions" {
		t.Fatalf("标签字段不完整: %+v", data.Items[0])
	}
	// 只查询 objects 且包含 0 使用量的标签仍应被过滤
	recorder = doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/tags?t=objects", "", "192.0.2.10:1000")
	_, data = decodeTagsResponse(t, recorder)
	if got := strings.Join(tagLabels(data.Items), ","); got != "桌子" {
		t.Fatalf("objects 标签 = %q", got)
	}

	// 将页大小改成 2，验证每页多查一条得到的 has_more 和稳定排序
	fixture.cfg.TagsPaginationLimit = 2
	recorder = doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/tags?t=emotions&t=actions", "", "192.0.2.10:1000")
	_, data = decodeTagsResponse(t, recorder)
	if got := strings.Join(tagLabels(data.Items), ","); got != "开心,微笑" || !data.Pagination.HasMore {
		t.Fatalf("页大小 2 的第 1 页 = %q, has_more=%v", got, data.Pagination.HasMore)
	}
	cursor := requireNextTagCursor(t, data)
	target := "/v1/tags?t=emotions&t=actions&cursor=" + url.QueryEscape(cursor)
	recorder = doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.10:1000")
	_, data = decodeTagsResponse(t, recorder)
	if got := strings.Join(tagLabels(data.Items), ","); got != "疲惫" || data.Pagination.HasMore || data.Pagination.Cursor != nil {
		t.Fatalf("页大小 2 的第 2 页 = %q, pagination=%+v", got, data.Pagination)
	}
}

// TestTagsContainsMatchingPriority 验证完全匹配、前缀匹配、包含匹配的优先级及 q 的规范化
func TestTagsContainsMatchingPriority(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertTagForTest(t, fixture.writer, "emotions", "开心", 5)
	insertTagForTest(t, fixture.writer, "emotions", "开心果", 3)
	insertTagForTest(t, fixture.writer, "emotions", "开心快乐", 1)
	insertTagForTest(t, fixture.writer, "emotions", "不开心", 100)
	insertTagForTest(t, fixture.writer, "emotions", "更开心", 50)
	insertTagForTest(t, fixture.writer, "emotions", "疲惫", 200)
	insertTagForTest(t, fixture.writer, "actions", "开心", 999)
	insertTagForTest(t, fixture.writer, "actions", "happy", 1)

	target := "/v1/tags?t=emotions&q=" + url.QueryEscape("开心")
	recorder := doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.11:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("标签搜索失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data := decodeTagsResponse(t, recorder)
	want := []string{"开心", "开心果", "开心快乐", "不开心", "更开心"}
	if got := tagLabels(data.Items); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Fatalf("匹配程度排序 = %v，期望 %v", got, want)
	}
	if data.Pagination.HasMore {
		t.Fatal("全部匹配标签不足一页时 has_more 应为 false")
	}
	// q 也需要经过繁体转简体规范化，才能使繁体输入命中简体标签
	target = "/v1/tags?t=emotions&q=" + url.QueryEscape("開心")
	recorder = doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.11:1000")
	_, data = decodeTagsResponse(t, recorder)
	if got := strings.Join(tagLabels(data.Items), ","); got != strings.Join(want, ",") {
		t.Fatalf("繁体关键词规范化后的排序 = %s", got)
	}
	// 大小写不敏感的英文关键词应该匹配规范化为小写的英文标签
	target = "/v1/tags?t=actions&q=HAPPY"
	recorder = doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.11:1000")
	_, data = decodeTagsResponse(t, recorder)
	if got := strings.Join(tagLabels(data.Items), ","); got != "happy" {
		t.Fatalf("英文标签查询 = %q", got)
	}
	// 没有任何包含匹配时返回空数组而不是错误
	target = "/v1/tags?t=emotions&q=" + url.QueryEscape("完全不存在")
	recorder = doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.11:1000")
	_, data = decodeTagsResponse(t, recorder)
	if data.Items == nil || len(data.Items) != 0 || data.Pagination.HasMore {
		t.Fatalf("无匹配结果 = %+v", data)
	}
}

// TestTagsCursorPaginationWithMatchRank 验证带 q 时游标包含匹配等级并且跨页顺序与直接排序一致
func TestTagsCursorPaginationWithMatchRank(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.TagsPaginationLimit = 2 })
	insertTagForTest(t, fixture.writer, "emotions", "开心", 5)
	insertTagForTest(t, fixture.writer, "emotions", "开心果", 9)
	insertTagForTest(t, fixture.writer, "emotions", "开心快乐", 4)
	insertTagForTest(t, fixture.writer, "emotions", "更开心", 30)
	insertTagForTest(t, fixture.writer, "emotions", "不开心", 20)
	insertTagForTest(t, fixture.writer, "actions", "开心", 100)

	base := "/v1/tags?t=emotions&q=" + url.QueryEscape("开心")
	target := base
	gotLabels := []string{}
	finished := false
	for page := 1; page <= 5; page++ {
		recorder := doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.16:1000")
		if recorder.Code != http.StatusOK {
			t.Fatalf("第 %d 页标签查询失败: %d %s", page, recorder.Code, recorder.Body.String())
		}
		_, data := decodeTagsResponse(t, recorder)
		gotLabels = append(gotLabels, tagLabels(data.Items)...)
		if !data.Pagination.HasMore {
			if data.Pagination.Cursor != nil {
				t.Fatalf("没有下一页时 cursor 应为 null: %+v", data.Pagination)
			}
			finished = true
			break
		}
		target = base + "&cursor=" + url.QueryEscape(requireNextTagCursor(t, data))
	}
	if !finished {
		t.Fatalf("游标翻页超过 5 页仍未结束，已得到 %v", gotLabels)
	}
	want := []string{"开心", "开心果", "开心快乐", "更开心", "不开心"}
	if !slices.Equal(gotLabels, want) {
		t.Fatalf("带 q 的游标分页顺序 = %v，期望 %v", gotLabels, want)
	}
}

// TestTagsValidationAndMethods 验证 t、q、cursor 的参数校验和错误响应格式
func TestTagsValidationAndMethods(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertTagForTest(t, fixture.writer, "emotions", "开心", 1)
	invalidTargets := []string{
		"/v1/tags",
		"/v1/tags?t=",
		"/v1/tags?t=unknown",
		"/v1/tags?t=emotions&q=" + url.QueryEscape(strings.Repeat("好", 21)),
		"/v1/tags?t=emotions&cursor=" + url.QueryEscape("not-a-cursor"),
		"/v1/tags?t=emotions&cursor=e30",
	}
	for _, target := range invalidTargets {
		recorder := doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.12:1000")
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: 状态码 = %d，期望 400; body=%s", target, recorder.Code, recorder.Body.String())
			continue
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest)
	}
	// 恰好 20 个 Unicode 码点的 q 是允许的
	target := "/v1/tags?t=emotions&q=" + url.QueryEscape(strings.Repeat("好", 20))
	recorder := doJSONRequest(t, fixture.handler, http.MethodGet, target, "", "192.0.2.12:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("20 码点 q 应被允许: %d %s", recorder.Code, recorder.Body.String())
	}
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/tags?t=emotions", "", "192.0.2.12:1000")
	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != http.MethodGet {
		t.Fatalf("错误方法响应 = %d Allow=%q", recorder.Code, recorder.Header().Get("Allow"))
	}
	assertErrorEnvelope(t, recorder, http.StatusMethodNotAllowed)
}
