package main

import (
	"net/url"
	"testing"
	"time"
)

// mustParseSiteURL 把测试站点根地址解析为 URL，失败时终止测试
// t 是当前测试
// raw 是待解析 URL
func mustParseSiteURL(t *testing.T, raw string) *url.URL {
	t.Helper()
	parsed, err := url.Parse(raw)
	if err != nil {
		t.Fatalf("解析 URL %q: %v", raw, err)
	}
	return parsed
}

// TestParseRecentCards 验证普通与旧版布局卡片、alt 字幕、正文回退字幕、相对链接及分页末页解析
func TestParseRecentCards(t *testing.T) {
	base := mustParseSiteURL(t, "https://as2.bitinn.net/")
	body := `<!doctype html><html><body>
<div class="card">
  <div class="card-image"><img src="/uploads/23/abc123.720p.jpg" alt="第一张字幕"></div>
  <div class="card-body"><p>不会采用</p></div>
  <div class="card-footer"><a href="/shot/abc123">详情</a></div>
</div>
<div class="card">
  <div class="card-image"><img src="https://as2.bitinn.net/uploads/legacy/99/oldshot99.1200.jpg"></div>
  <div class="card-body"><p>  <span>第二张</span>字幕  </p></div>
  <div class="card-footer"><a href="https://as2.bitinn.net/shot/oldshot99/">详情</a></div>
</div>
<div class="card"><a href="/about">广告</a></div>
<div class="pagination">
  <a href="/recent">1</a><a href="/recent/2/">2</a><a href="/recent/3">3</a>
  <a href="https://other.example/recent/99">外部</a>
</div>
</body></html>`
	shots, lastPage, err := parseRecent([]byte(body), base)
	if err != nil {
		t.Fatalf("parseRecent: %v", err)
	}
	if lastPage != 3 {
		t.Fatalf("lastPage = %d，期望 3", lastPage)
	}
	if len(shots) != 2 {
		t.Fatalf("shots 数量 = %d，期望 2: %+v", len(shots), shots)
	}
	if shots[0].ID != "abc123" || shots[0].Subtitle != "第一张字幕" || shots[0].OldLayout ||
		shots[0].ImageURL != "https://as2.bitinn.net/uploads/23/abc123.1080p.jpg" {
		t.Fatalf("普通卡片解析错误: %+v", shots[0])
	}
	if shots[1].ID != "oldshot99" || shots[1].Subtitle != "第二张字幕" || !shots[1].OldLayout ||
		shots[1].ImageURL != "https://as2.bitinn.net/uploads/legacy/99/oldshot99.1200.jpg" {
		t.Fatalf("旧版布局卡片解析错误: %+v", shots[1])
	}
}

// TestParseRecentErrors 验证空列表、缺失分页、缺失卡片组件和非法缩略图路径不会被静默接受
func TestParseRecentErrors(t *testing.T) {
	base := mustParseSiteURL(t, "https://as2.bitinn.net/")
	cases := map[string]string{
		"无卡片":     `<div class="pagination"><a href="/recent/1">1</a></div>`,
		"无分页":     `<div class="card"><img src="/uploads/23/abc123.720p.jpg" alt="x"><a href="/shot/abc123">x</a></div>`,
		"卡片缺链接":   `<div class="card"><img src="/uploads/23/abc123.720p.jpg" alt="x"></div><div class="pagination"><a href="/recent/1">1</a></div>`,
		"卡片缺图片":   `<div class="card"><a href="/shot/abc123">x</a></div><div class="pagination"><a href="/recent/1">1</a></div>`,
		"缩略图路径不对": `<div class="card"><img src="/uploads/23/other.720p.jpg" alt="x"><a href="/shot/abc123">x</a></div><div class="pagination"><a href="/recent/1">1</a></div>`,
		"错误站点图片":  `<div class="card"><img src="https://evil.example/uploads/23/abc123.720p.jpg" alt="x"><a href="/shot/abc123">x</a></div><div class="pagination"><a href="/recent/1">1</a></div>`,
	}
	for name, body := range cases {
		if _, _, err := parseRecent([]byte(body), base); err == nil {
			t.Errorf("%s 应该返回解析错误", name)
		}
	}
}

// TestParseRobotsAndRules 验证 User-agent 组选择、Crawl-delay、最长规则优先和通配符匹配
func TestParseRobotsAndRules(t *testing.T) {
	body := `
# 通用组不应覆盖更具体的组
User-agent: *
Disallow: /

User-agent: AnimeShotArchive
Disallow: /private
Allow: /private/open
Disallow: /images/*.jpg$
Crawl-delay: 1.5

User-agent: AnotherBot
Disallow: /ignored
`
	rules := parseRobots([]byte(body), crawlerUserAgent)
	if rules.crawlDelay != 1500*time.Millisecond {
		t.Fatalf("crawlDelay = %s", rules.crawlDelay)
	}
	checks := map[string]bool{
		"/recent":              true,
		"/private/x":           false,
		"/private/open/x":      true,
		"/images/a.jpg":        false,
		"/images/a.jpg?size=1": true,
		"/ignored":             true,
	}
	for target, want := range checks {
		if got := rules.allowed(target); got != want {
			t.Errorf("allowed(%q) = %v，期望 %v", target, got, want)
		}
	}
	if allowed := parseRobots([]byte("User-agent: *\nDisallow: /\n"), crawlerUserAgent).allowed("/recent"); allowed {
		t.Fatal("只有 wildcard 组时 Disallow: / 应生效")
	}
	if allowed := parseRobots(nil, crawlerUserAgent).allowed("/recent"); !allowed {
		t.Fatal("没有 robots 规则时应允许所有路径")
	}
	// 同长度规则冲突时 Allow 优先
	tie := parseRobots([]byte("User-agent: *\nDisallow: /x\nAllow: /x\n"), crawlerUserAgent)
	if !tie.allowed("/x") {
		t.Fatal("同长度规则冲突时 Allow 应优先")
	}
	disallowOnly := parseRobots([]byte("User-agent: *\nDisallow: /x\n"), crawlerUserAgent)
	if disallowOnly.allowed("/xy") {
		t.Fatal("无末尾锚点的 Disallow 路径应按前缀匹配 /xy")
	}
}

// TestParseRobotsPatterns 验证通配符、末尾锚点和无锚点前缀语义
func TestParseRobotsPatterns(t *testing.T) {
	cases := []struct {
		pattern string
		target  string
		want    bool
	}{
		{"/private", "/private/a", true},
		{"/private$", "/private/a", false},
		{"/private$", "/private", true},
		{"/a/*/c", "/a/b/cd", true},
		{"/a/*/c", "/a/b/d", false},
		{"*.jpg$", "/x/y.jpg", true},
		{"*.jpg$", "/x/y.jpg.png", false},
		{"*.jpg$", "/a.jpg/b.jpg", true},
		{"/a/*/c", "/a/x/y/c/tail", true},
	}
	for _, tc := range cases {
		if got := robotsPatternMatches(tc.pattern, tc.target); got != tc.want {
			t.Errorf("robotsPatternMatches(%q, %q) = %v，期望 %v", tc.pattern, tc.target, got, tc.want)
		}
	}
}

// TestSyncOptionsValidation 验证 URL 规范化和页数、延迟参数边界
func TestSyncOptionsValidation(t *testing.T) {
	options := syncOptions{URL: "https://as2.bitinn.net/", StartPage: 1, DelayMin: 0, DelayMax: 0}
	if err := options.validate(); err != nil {
		t.Fatal(err)
	}
	if options.URL != "https://as2.bitinn.net" {
		t.Fatalf("URL 未去除尾部斜杠: %q", options.URL)
	}
	invalid := []syncOptions{
		{URL: "ftp://example.com", StartPage: 1},
		{URL: "https://example.com/path", StartPage: 1},
		{URL: "https://example.com?q=1", StartPage: 1},
		{URL: "https://example.com", StartPage: 0},
		{URL: "https://example.com", StartPage: 1, MaxPages: -1},
		{URL: "https://example.com", StartPage: 1, DelayMin: -1, DelayMax: 1},
		{URL: "https://example.com", StartPage: 1, DelayMin: 2, DelayMax: 1},
	}
	for _, option := range invalid {
		if err := option.validate(); err == nil {
			t.Errorf("validate(%+v) 应失败", option)
		}
	}
}
