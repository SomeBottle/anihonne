package main

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
)

// imageIDs 返回查询结果中各截图的 image_id，便于断言排序
// items 是接口返回的截图列表
func imageIDs(items []queryItem) []string {
	result := make([]string, len(items))
	for index, item := range items {
		result[index] = item.ImageID
	}
	return result
}

// TestQueryEmptyOrdersByCreatedAtAndPaginates 验证空 q 时按创建时间倒序用游标分页并以 LIMIT+1 判断 has_more
func TestQueryEmptyOrdersByCreatedAtAndPaginates(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.QueryPaginationLimit = 2 })
	for index := 1; index <= 5; index++ {
		insertSearchShot(t, fixture.writer, seedSearchShot{
			imageID:   "doc" + string(rune('0'+index)),
			imagePath: "pictures/2024/1/doc" + string(rune('0'+index)) + ".jpg",
			imageURL:  "https://img.test/doc" + string(rune('0'+index)) + ".jpg",
			subtitle:  "第" + string(rune('0'+index)) + "张",
			createdAt: int64(index * 100),
		})
	}
	recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{}`, "192.0.2.1:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	msg, data := decodeQueryResponse(t, recorder)
	if msg != "OK" {
		t.Fatalf("msg = %q", msg)
	}
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"doc5", "doc4"}) {
		t.Fatalf("第一页 image_id = %v", got)
	}
	cursor := requireNextQueryCursor(t, data)
	item := data.Items[0]
	if item.SourceURL != "https://as2.bitinn.net/shot/doc5" ||
		item.ImageURL != "https://img.test/doc5.jpg" || item.Subtitle != "第5张" || item.CreatedAt != 500 {
		t.Fatalf("响应条目字段不正确: %+v", item)
	}
	if strings.Contains(recorder.Body.String(), `"tags":null`) || strings.Contains(recorder.Body.String(), `"items":null`) {
		t.Fatalf("空列表应输出 [] 而不是 null: %s", recorder.Body.String())
	}
	if data.Items[0].Tags == nil || len(data.Items[0].Tags) != 0 {
		t.Fatalf("无标签条目的 tags 应为非 nil 空切片: %#v", data.Items[0].Tags)
	}

	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", queryJSON(t, map[string]any{"cursor": cursor}), "192.0.2.1:1000")
	_, data = decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"doc3", "doc2"}) {
		t.Fatalf("第二页结果 = %v, pagination=%+v", got, data.Pagination)
	}
	cursor = requireNextQueryCursor(t, data)
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", queryJSON(t, map[string]any{"cursor": cursor}), "192.0.2.1:1000")
	_, data = decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"doc1"}) || data.Pagination.HasMore || data.Pagination.Cursor != nil {
		t.Fatalf("第三页结果 = %v, pagination=%+v", got, data.Pagination)
	}
}

// TestQueryCursorHandlesEqualSortFields 验证 priority、score、created_at 都相同时用 id 倒序继续翻页
func TestQueryCursorHandlesEqualSortFields(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.QueryPaginationLimit = 1 })
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "first", imagePath: "pictures/2024/1/first.jpg",
		subtitle: "开心", createdAt: 100,
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "second", imagePath: "pictures/2024/1/second.jpg",
		subtitle: "开心", createdAt: 100,
	})
	recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{"q":"开心"}`, "192.0.2.5:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data := decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"second"}) {
		t.Fatalf("第一页应取 ID 较大的截图，得到 %v", got)
	}
	cursor := requireNextQueryCursor(t, data)
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query",
		queryJSON(t, map[string]any{"q": "开心", "cursor": cursor}), "192.0.2.5:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("第二页查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data = decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"first"}) || data.Pagination.HasMore || data.Pagination.Cursor != nil {
		t.Fatalf("第二页结果 = %v, pagination=%+v", got, data.Pagination)
	}
}

// TestQueryCursorWithTagFilter 验证带标签筛选时游标条件与标签参数按正确顺序绑定
func TestQueryCursorWithTagFilter(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.QueryPaginationLimit = 1 })
	for _, shot := range []seedSearchShot{
		{imageID: "old", imagePath: "pictures/2024/1/old.jpg", subtitle: "开心", createdAt: 100, emotions: []string{"开心"}},
		{imageID: "new", imagePath: "pictures/2024/1/new.jpg", subtitle: "开心", createdAt: 200, emotions: []string{"开心"}},
		{imageID: "untagged", imagePath: "pictures/2024/1/untagged.jpg", subtitle: "开心", createdAt: 300},
	} {
		insertSearchShot(t, fixture.writer, shot)
	}
	happyID := tagIDFor(t, fixture.writer, "emotions", "开心")
	for _, q := range []string{"", "开心"} {
		values := map[string]any{"filters": map[string]any{"tags": []int64{happyID}}}
		if q != "" {
			values["q"] = q
		}
		got := []string{}
		for page := 1; page <= 3; page++ {
			recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", queryJSON(t, values), "192.0.2.6:1000")
			if recorder.Code != http.StatusOK {
				t.Fatalf("q=%q 第 %d 页查询失败: %d %s", q, page, recorder.Code, recorder.Body.String())
			}
			_, data := decodeQueryResponse(t, recorder)
			got = append(got, imageIDs(data.Items)...)
			if !data.Pagination.HasMore {
				break
			}
			values["cursor"] = requireNextQueryCursor(t, data)
		}
		if want := []string{"new", "old"}; !slices.Equal(got, want) {
			t.Fatalf("q=%q 带标签筛选的游标分页结果 = %v，期望 %v", q, got, want)
		}
	}
}

// TestQueryFiltersIntersectAndBuildImageURL 验证标签交集、标签去重、图片 URL 拼接与关联标签排序
func TestQueryFiltersIntersectAndBuildImageURL(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.ImageBaseURL = "https://cdn.example/base/" })
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "alpha", imagePath: "pictures/2024/1/alpha.jpg", imageURL: "https://origin/alpha.jpg",
		subtitle: "alpha", createdAt: 100, emotions: []string{"开心"}, actions: []string{"微笑"},
		meaning: "庆祝", searchQueries: []string{"开心地笑"},
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "beta", imagePath: "pictures/2024/1/beta.jpg",
		subtitle: "beta", createdAt: 200, emotions: []string{"开心"},
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "gamma", imagePath: "pictures/2024/1/gamma.jpg", imageURL: "https://origin/gamma.jpg",
		subtitle: "gamma", createdAt: 300, actions: []string{"微笑"},
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "delta", imagePath: "pictures/2024/1/delta.jpg",
		subtitle: "delta", createdAt: 400,
	})
	happyID := tagIDFor(t, fixture.writer, "emotions", "开心")
	smileID := tagIDFor(t, fixture.writer, "actions", "微笑")

	body := queryJSON(t, map[string]any{"filters": map[string]any{"tags": []int64{happyID, smileID, happyID}}})
	recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.2:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("交集查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data := decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"alpha"}) {
		t.Fatalf("标签交集结果 = %v", got)
	}
	item := data.Items[0]
	if item.ImageURL != "https://cdn.example/base/pictures/2024/1/alpha.jpg" {
		t.Fatalf("拼接后的 image_url = %q", item.ImageURL)
	}
	if len(item.Tags) != 2 || item.Tags[0].Type != "actions" || item.Tags[0].Label != "微笑" ||
		item.Tags[1].Type != "emotions" || item.Tags[1].Label != "开心" || item.Tags[0].UsageCount != 2 || item.Tags[1].UsageCount != 2 {
		t.Fatalf("关联标签内容或排序不正确: %+v", item.Tags)
	}

	// 单个标签筛选按创建时间倒序；同时验证数据库中 image_url 为 NULL 且未配置 BaseURL 时返回空字符串
	body = queryJSON(t, map[string]any{"filters": map[string]any{"tags": []int64{happyID}}})
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.2:1000")
	_, data = decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"beta", "alpha"}) {
		t.Fatalf("单标签结果 = %v", got)
	}
	api := fixture.handler.(*api)
	api.cfg.ImageBaseURL = ""
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.2:1000")
	_, data = decodeQueryResponse(t, recorder)
	if data.Items[0].ImageURL != "" || data.Items[1].ImageURL != "https://origin/alpha.jpg" {
		t.Fatalf("未配置 BaseURL 时应回退数据库 image_url: %+v", data.Items)
	}
	// 不存在的标签不会产生结果，也不会报错
	body = queryJSON(t, map[string]any{"filters": map[string]any{"tags": []int64{happyID, 999999}}})
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.2:1000")
	_, data = decodeQueryResponse(t, recorder)
	if len(data.Items) != 0 || data.Pagination.HasMore {
		t.Fatalf("不存在标签的筛选结果应为空: %+v", data)
	}
}

// TestQueryPrefersMainHitsThenPinyinHits 验证主索引命中优先于拼音补充命中，并验证带 q 的标签筛选
func TestQueryPrefersMainHitsThenPinyinHits(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "pinyin", imagePath: "pictures/2024/1/pinyin.jpg", imageURL: "https://origin/pinyin.jpg",
		subtitle: "你好", createdAt: 500, emotions: []string{"疲惫"}, meaning: "打招呼",
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "main", imagePath: "pictures/2024/1/main.jpg", imageURL: "https://origin/main.jpg",
		subtitle: "nihao", createdAt: 100, emotions: []string{"开心"}, meaning: "问候",
	})
	recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{"q":"nihao"}`, "192.0.2.3:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("全文查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data := decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"main", "pinyin"}) {
		t.Fatalf("全文结果应按主索引优先排序，得到 %v", got)
	}
	// 该请求命中主索引的 nihao 拼音检索条件不能只因为创建时间更晚就把拼音命中排前面
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{"q":"你好"}`, "192.0.2.3:1000")
	_, data = decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"pinyin"}) {
		t.Fatalf("中文查询结果 = %v", got)
	}
	tiredID := tagIDFor(t, fixture.writer, "emotions", "疲惫")
	body := queryJSON(t, map[string]any{"q": "nihao", "filters": map[string]any{"tags": []int64{tiredID}}})
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.3:1000")
	_, data = decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"pinyin"}) {
		t.Fatalf("带标签筛选的全文结果 = %v", got)
	}
}

// TestQueryRanksPhraseBeforeLooseChars 验证完整短语命中的高优先级会排在新创建的单字宽松命中之前
func TestQueryRanksPhraseBeforeLooseChars(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "worried", imagePath: "pictures/2024/1/worried.jpg",
		subtitle: "开始担心明天", createdAt: 300,
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "happy", imagePath: "pictures/2024/1/happy.jpg",
		subtitle: "今天也要开心", createdAt: 100,
	})
	recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{"q":"开心"}`, "192.0.2.30:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data := decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"happy", "worried"}) {
		t.Fatalf("应优先返回完整短语命中再返回单字宽松命中，得到 %v", got)
	}
}

// TestQueryReturnsLooseMatchesWhenJiebaHasNoHits 验证 jieba 零命中时仍返回单字宽松命中且支持一致分页
func TestQueryReturnsLooseMatchesWhenJiebaHasNoHits(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.QueryPaginationLimit = 1 })
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "looseA", imagePath: "pictures/2024/1/looseA.jpg",
		subtitle: "我不太想上班", createdAt: 100,
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "looseB", imagePath: "pictures/2024/1/looseB.jpg",
		subtitle: "不很想上班", createdAt: 200,
	})
	recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{"q":"不想上班"}`, "192.0.2.31:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("宽松匹配查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data := decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"looseB"}) || !data.Pagination.HasMore {
		t.Fatalf("第一页宽松匹配结果 = %v, pagination=%+v", got, data.Pagination)
	}
	cursor := requireNextQueryCursor(t, data)
	body := queryJSON(t, map[string]any{"q": "不想上班", "cursor": cursor})
	recorder = doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.31:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("第二页宽松匹配查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data = decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"looseA"}) || data.Pagination.HasMore || data.Pagination.Cursor != nil {
		t.Fatalf("第二页宽松匹配结果 = %v, pagination=%+v", got, data.Pagination)
	}
}

// TestQueryKeepsHigherPriorityHitBeforeLooseMatch 验证同一查询会返回两级命中且完整短语排在单字宽松之前
func TestQueryKeepsHigherPriorityHitBeforeLooseMatch(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "exact", imagePath: "pictures/2024/1/exact.jpg",
		subtitle: "我不想上班，累死我了", createdAt: 100,
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "loose", imagePath: "pictures/2024/1/loose.jpg",
		subtitle: "我不太想上班", createdAt: 200,
	})
	recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{"q":"不想上班"}`, "192.0.2.32:1000")
	if recorder.Code != http.StatusOK {
		t.Fatalf("查询失败: %d %s", recorder.Code, recorder.Body.String())
	}
	_, data := decodeQueryResponse(t, recorder)
	if got := imageIDs(data.Items); !slices.Equal(got, []string{"exact", "loose"}) {
		t.Fatalf("完整短语命中应排在单字宽松命中之前，得到 %v", got)
	}
}

// TestQueryRanksFourMatchPrioritiesAndDeduplicates 验证三档命中的顺序、同一截图去重及跨档游标分页
func TestQueryRanksFourMatchPrioritiesAndDeduplicates(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.QueryPaginationLimit = 1 })
	// 三条字幕的创建时间依次递增，但匹配级别依次降低，用来验证 priority 优先于时间
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "phrase", imagePath: "pictures/2024/1/phrase.jpg",
		subtitle: "今天不想上班", createdAt: 100,
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "jieba", imagePath: "pictures/2024/1/jieba.jpg",
		subtitle: "不想去上班", createdAt: 200,
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "loose", imagePath: "pictures/2024/1/loose.jpg",
		subtitle: "我不太想上班", createdAt: 300,
	})
	got := []string{}
	body := `{"q":"不想上班"}`
	for page := 1; page <= 4; page++ {
		recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.33:1000")
		if recorder.Code != http.StatusOK {
			t.Fatalf("查询第 %d 页失败: %d %s", page, recorder.Code, recorder.Body.String())
		}
		_, data := decodeQueryResponse(t, recorder)
		got = append(got, imageIDs(data.Items)...)
		if !data.Pagination.HasMore {
			if data.Pagination.Cursor != nil {
				t.Fatalf("没有下一页时 cursor 应为 null: %+v", data.Pagination)
			}
			break
		}
		body = queryJSON(t, map[string]any{"q": "不想上班", "cursor": requireNextQueryCursor(t, data)})
	}
	if !slices.Equal(got, []string{"phrase", "jieba", "loose"}) {
		t.Fatalf("三档排序、去重或游标分页结果不正确，得到 %v", got)
	}
}

// TestFullTextExpressionTiers 验证表达式的优先级和同索引表重复表达式省略规则
func TestFullTextExpressionTiers(t *testing.T) {
	cases := []struct {
		name       string
		expression fullTextExpressions
		want       []fullTextTier
	}{
		{
			name:       "三种表达式都不同",
			expression: fullTextExpressions{phraseMatch: `"p"`, jiebaMatch: `"j"`, simpleMatch: `"s"`, usePinyin: true},
			want:       []fullTextTier{{0, `"p"`, false}, {1, `"j"`, false}, {2, `"s"`, false}, {3, `"s"`, true}},
		},
		{
			name:       "完整短语等于 jieba",
			expression: fullTextExpressions{phraseMatch: `"p"`, jiebaMatch: `"p"`, simpleMatch: `"s"`, usePinyin: true},
			want:       []fullTextTier{{0, `"p"`, false}, {2, `"s"`, false}, {3, `"s"`, true}},
		},
		{
			name:       "jieba 等于 simple",
			expression: fullTextExpressions{phraseMatch: `"p"`, jiebaMatch: `"j"`, simpleMatch: `"j"`, usePinyin: true},
			want:       []fullTextTier{{0, `"p"`, false}, {1, `"j"`, false}, {3, `"j"`, true}},
		},
		{
			name:       "三种表达式完全相同",
			expression: fullTextExpressions{phraseMatch: `"x"`, jiebaMatch: `"x"`, simpleMatch: `"x"`, usePinyin: true},
			want:       []fullTextTier{{0, `"x"`, false}, {3, `"x"`, true}},
		},
		{
			name:       "纯中文查询不启用拼音档",
			expression: fullTextExpressions{phraseMatch: `"p"`, jiebaMatch: `"j"`, simpleMatch: `"s"`},
			want:       []fullTextTier{{0, `"p"`, false}, {1, `"j"`, false}, {2, `"s"`, false}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := tc.expression.tiers()
			if len(got) != len(tc.want) {
				t.Fatalf("tiers = %+v，期望 %+v", got, tc.want)
			}
			for index := range got {
				if got[index] != tc.want[index] {
					t.Fatalf("tiers[%d] = %+v，期望 %+v", index, got[index], tc.want[index])
				}
			}
		})
	}
}

// TestBuildFullTextExpressionsEscapesPhraseQuotes 验证完整短语表达式会转义查询中的双引号
func TestBuildFullTextExpressionsEscapesPhraseQuotes(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	tx, err := fixture.reader.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	expressions, err := buildFullTextExpressions(context.Background(), tx, `他说"开心"`)
	if err != nil {
		t.Fatal(err)
	}
	if expressions.phraseMatch != `"他说""开心"""` {
		t.Fatalf("phraseMatch = %q", expressions.phraseMatch)
	}
	if expressions.jiebaMatch == "" || expressions.simpleMatch == "" {
		t.Fatalf("jieba/simple 表达式不应为空: %+v", expressions)
	}
	if expressions.usePinyin {
		t.Fatal("纯中文查询不应启用拼音索引")
	}
	expressions, err = buildFullTextExpressions(context.Background(), tx, "nihao")
	if err != nil {
		t.Fatal(err)
	}
	if !expressions.usePinyin {
		t.Fatal("包含 ASCII 字母的查询应启用拼音索引")
	}
}

// TestMultiTierDedupKeepsHigherPriorityScore 验证同截图命中多档时保留最高优先级及其 BM25 分数
func TestMultiTierDedupKeepsHigherPriorityScore(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "happy", imagePath: "pictures/2024/1/happy.jpg",
		subtitle: "开心", createdAt: 100,
	})
	tx, err := fixture.reader.BeginTx(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	expressions, err := buildFullTextExpressions(context.Background(), tx, "开心")
	if err != nil {
		t.Fatal(err)
	}
	tiers := expressions.tiers()
	if len(tiers) != 2 || tiers[0].priority != 0 || tiers[1].priority != 2 {
		t.Fatalf("开心 查询应生成完整短语和单字宽松两档，得到 %+v", tiers)
	}
	singleTier, err := queryShotPage(context.Background(), tx, tiers[:1], nil, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	multiTier, err := queryShotPage(context.Background(), tx, tiers, nil, nil, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(singleTier) != 1 || len(multiTier) != 1 {
		t.Fatalf("应各返回一条结果，单档=%+v 多档=%+v", singleTier, multiTier)
	}
	if multiTier[0].id != singleTier[0].id || multiTier[0].priority != singleTier[0].priority ||
		multiTier[0].score != singleTier[0].score {
		t.Fatalf("多档去重后的优先级或分数错误: 单档=%+v 多档=%+v", singleTier[0], multiTier[0])
	}
}

// TestQueryValidationAndErrors 验证请求体、限制和 HTTP 方法错误都以统一 JSON 结构返回
func TestQueryValidationAndErrors(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) { cfg.QueryRateLimit = 100 })
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "doc", imagePath: "pictures/2024/1/doc.jpg", imageURL: "https://origin/doc.jpg",
		subtitle: "你好", createdAt: 100,
	})
	validTenTags := make([]int64, 0, 11)
	for id := int64(1); id <= 10; id++ {
		validTenTags = append(validTenTags, id)
	}
	validTenTags = append(validTenTags, 1)
	invalidBodies := map[string]string{
		"q 超过 50 码点":  `{"q":"` + strings.Repeat("好", 51) + `"}`,
		"11 个唯一标签":    queryJSON(t, map[string]any{"filters": map[string]any{"tags": []int64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11}}}),
		"非正标签":        `{"filters":{"tags":[0]}}`,
		"负标签":         `{"filters":{"tags":[-1]}}`,
		"旧 page 字段":   `{"page":0}`,
		"cursor 类型错误": `{"cursor":1}`,
		"cursor 编码错误": `{"cursor":"not-a-cursor"}`,
		"cursor 内容无效": `{"cursor":"e30"}`,
		"未知字段":        `{"unexpected":true}`,
		"非对象":         `[]`,
		"null":        `null`,
		"非法 JSON":     `{"q":`,
		"多个 JSON 值":   `{} {}`,
		"空请求体":        ``,
	}
	for name, body := range invalidBodies {
		recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.4:1000")
		if recorder.Code != http.StatusBadRequest {
			t.Errorf("%s: 状态码 = %d，期望 400; body=%s", name, recorder.Code, recorder.Body.String())
			continue
		}
		assertErrorEnvelope(t, recorder, http.StatusBadRequest)
	}

	validBodies := []string{
		`{"q":"` + strings.Repeat("好", 50) + `"}`,
		queryJSON(t, map[string]any{"filters": map[string]any{"tags": validTenTags}}),
		`{"q":"   "}`,
		`{"q":"\" OR 1=1 --"}`,
		`{"cursor":null}`,
		`{"cursor":""}`,
	}
	for _, body := range validBodies {
		recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", body, "192.0.2.4:1000")
		if recorder.Code != http.StatusOK {
			t.Errorf("有效请求 %q 状态码 = %d; body=%s", body, recorder.Code, recorder.Body.String())
		}
	}

	recorder := doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/query", "", "192.0.2.4:1000")
	if recorder.Code != http.StatusMethodNotAllowed || recorder.Header().Get("Allow") != http.MethodPost {
		t.Fatalf("错误方法响应 = %d Allow=%q", recorder.Code, recorder.Header().Get("Allow"))
	}
	assertErrorEnvelope(t, recorder, http.StatusMethodNotAllowed)
	recorder = doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/not-found", "", "192.0.2.4:1000")
	if recorder.Code != http.StatusNotFound {
		t.Fatalf("未知路径状态码 = %d", recorder.Code)
	}
	assertErrorEnvelope(t, recorder, http.StatusNotFound)
}
