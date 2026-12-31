package main

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"math/rand"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/net/html"
)

const (
	// crawlerUserAgent 是访问 animeshot 站点时使用的固定 User-Agent
	crawlerUserAgent = "AnimeShotArchive/1.0"
	// maxSiteResponseBytes 限制单次站点响应读取量，防止异常页面耗尽内存
	maxSiteResponseBytes = 32 << 20
	// siteRequestAttempts 是单个站点请求包含首次尝试在内的最多尝试次数
	siteRequestAttempts = 3
)

var (
	// shotIDPattern 校验站点允许的截图 ID 字符和长度
	shotIDPattern = regexp.MustCompile(`^[a-zA-Z0-9_-]{2,100}$`)
	// shotDetailPattern 匹配同站点详情页路径并捕获截图 ID
	shotDetailPattern = regexp.MustCompile(`^/shot/([a-zA-Z0-9_-]{2,100})/?$`)
	// recentPagePattern 匹配分页链接路径并捕获页码
	recentPagePattern = regexp.MustCompile(`^/recent/([0-9]+)/?$`)
)

// crawlShot 是列表页解析出的一条待处理截图信息
type crawlShot struct {
	// ID 是截图唯一标识
	ID string `json:"id"`
	// Subtitle 是列表页提供的原始字幕
	Subtitle string `json:"subtitle"`
	// OldLayout 表示该截图属于旧版布局并使用 1200 后缀
	OldLayout bool `json:"old_layout"`
	// ImageURL 是可下载的完整图像地址
	ImageURL string `json:"image_url"`
}

// siteClient 串行管理站点请求，保证列表、图片、robots 与重试共享同一个限速器
type siteClient struct {
	// base 是已规范化的站点根 URL
	base *url.URL
	// delayMin 是相邻请求完成与下次请求之间的最小等待时间
	delayMin time.Duration
	// delayMax 是相邻请求完成与下次请求之间的最大等待时间
	delayMax time.Duration
	// siteDelay 是 robots.txt 指定的抓取延迟
	siteDelay time.Duration
	// lastFinished 是上一个站点请求完成的时间
	lastFinished time.Time
	// mu 同时保护限速状态并将实际操作串行化
	mu sync.Mutex
	// rng 为请求间隔添加随机抖动
	rng *rand.Rand
	// httpClient 是不自动跟随重定向的 HTTP 客户端
	httpClient *http.Client
	// robots 是解析后的 robots.txt 规则，nil 表示尚未检查或没有该文件
	robots *robotsRules
}

// newSiteClient 创建访问指定站点的限速 HTTP 客户端
// base 是站点根 URL，必须没有查询参数和片段
// delayMin 和 delayMax 是请求间隔的秒数上下限
func newSiteClient(base *url.URL, delayMin, delayMax float64) *siteClient {
	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: 45 * time.Second,
		IdleConnTimeout:       90 * time.Second,
		MaxIdleConns:          8,
	}
	copied := *base
	return &siteClient{
		base:     &copied,
		delayMin: time.Duration(delayMin * float64(time.Second)),
		delayMax: time.Duration(delayMax * float64(time.Second)),
		httpClient: &http.Client{
			Transport: transport,
			Timeout:   2 * time.Minute,
			CheckRedirect: func(_ *http.Request, _ []*http.Request) error {
				return http.ErrUseLastResponse
			},
		},
		rng: rand.New(rand.NewSource(time.Now().UnixNano())),
	}
}

// close 释放站点客户端保持的空闲连接
func (c *siteClient) close() {
	c.httpClient.CloseIdleConnections()
}

// recentPageURL 根据页码构造站点列表页地址，第一页保持参考脚本的 /recent 形式
// page 是大于等于 1 的列表页页码
func (c *siteClient) recentPageURL(page int) string {
	target := "/recent"
	if page > 1 {
		target = "/recent/" + strconv.Itoa(page)
	}
	return c.base.ResolveReference(&url.URL{Path: target}).String()
}

// checkRobots 读取并解析 robots.txt，检查是否可以访问列表页并应用抓取延迟
// ctx 用于取消 robots.txt 请求
func (c *siteClient) checkRobots(ctx context.Context) error {
	robotsURL := c.base.ResolveReference(&url.URL{Path: "/robots.txt"}).String()
	body, missing, err := c.get(ctx, robotsURL, true)
	if err != nil {
		return fmt.Errorf("读取 robots.txt: %w", err)
	}
	if missing {
		c.robots = &robotsRules{}
		return nil
	}
	rules := parseRobots(body, crawlerUserAgent)
	c.robots = &rules
	c.siteDelay = rules.crawlDelay
	if !rules.allowed("/recent") {
		return fmt.Errorf("robots.txt 禁止访问 %s", c.recentPageURL(1))
	}
	return nil
}

// wait 在持有 mu 时等待到下一个允许发出请求的时间
// ctx 用于在等待期间响应取消信号
func (c *siteClient) wait(ctx context.Context) error {
	if c.lastFinished.IsZero() {
		return nil
	}
	delay := c.delayMin
	if c.delayMax > c.delayMin {
		delay += time.Duration(c.rng.Int63n(int64(c.delayMax-c.delayMin) + 1))
	}
	if c.siteDelay > delay {
		delay = c.siteDelay
	}
	wait := time.Until(c.lastFinished.Add(delay))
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

// get 以统一限速策略请求给定站点 URL，并处理缺失资源、重试和常见 HTTP 错误
// ctx 用于取消等待、请求和读取响应
// target 是完整的请求地址
// allowMissing 为 true 时把 404/410 作为正常的缺失结果返回
// 返回响应体、资源是否缺失以及错误
func (c *siteClient) get(ctx context.Context, target string, allowMissing bool) ([]byte, bool, error) {
	parsed, err := url.Parse(target)
	if err != nil {
		return nil, false, fmt.Errorf("解析站点 URL: %w", err)
	}
	c.mu.Lock()
	defer c.mu.Unlock()

	if c.robots != nil && !c.robots.allowed(requestTarget(parsed)) {
		return nil, false, fmt.Errorf("robots.txt 禁止访问 %s", target)
	}
	for attempt := 0; attempt < siteRequestAttempts; attempt++ {
		if err := c.wait(ctx); err != nil {
			return nil, false, err
		}
		request, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
		if err != nil {
			return nil, false, fmt.Errorf("创建站点请求: %w", err)
		}
		request.Header.Set("User-Agent", crawlerUserAgent)
		request.Header.Set("Accept", "text/html,image/jpeg,image/*,*/*;q=0.8")
		response, err := c.httpClient.Do(request)
		if err != nil {
			c.lastFinished = time.Now()
			if ctx.Err() != nil {
				return nil, false, ctx.Err()
			}
			if attempt == siteRequestAttempts-1 {
				return nil, false, fmt.Errorf("请求站点失败 %s: %w", target, err)
			}
			wait := time.Duration(1<<attempt) * time.Second
			log.Printf("站点请求失败，%s 后重试: %v", wait, err)
			if err := sleepContext(ctx, wait); err != nil {
				return nil, false, err
			}
			continue
		}
		body, readErr := io.ReadAll(io.LimitReader(response.Body, maxSiteResponseBytes+1))
		_ = response.Body.Close()
		// 以完整读取响应为请求完成点，保证大图片下载后的下一次请求也等待完整延迟
		c.lastFinished = time.Now()
		if readErr != nil {
			return nil, false, fmt.Errorf("读取站点响应 %s: %w", target, readErr)
		}
		if len(body) > maxSiteResponseBytes {
			return nil, false, fmt.Errorf("站点响应超过 %d 字节: %s", maxSiteResponseBytes, target)
		}
		status := response.StatusCode
		if status == http.StatusOK {
			return body, false, nil
		}
		if allowMissing && (status == http.StatusNotFound || status == http.StatusGone) {
			return nil, true, nil
		}
		if status == http.StatusUnauthorized || status == http.StatusForbidden || status == http.StatusTooManyRequests {
			hint := response.Header.Get("Retry-After")
			if hint != "" {
				return nil, false, fmt.Errorf("站点返回 HTTP %d（Retry-After: %s）: %s", status, hint, target)
			}
			return nil, false, fmt.Errorf("站点返回 HTTP %d: %s", status, target)
		}
		retryable := status == http.StatusRequestTimeout || status >= 500 && status <= 599
		if !retryable || attempt == siteRequestAttempts-1 {
			return nil, false, fmt.Errorf("站点返回 HTTP %d: %s", status, target)
		}
		wait := time.Duration(1<<attempt) * time.Second
		if hint := parseRetryAfter(response.Header.Get("Retry-After"), time.Now()); hint > wait {
			wait = hint
		}
		if wait > 5*time.Minute {
			return nil, false, fmt.Errorf("站点要求等待 %s 后重试，停止本次请求: %s", wait.Round(time.Second), target)
		}
		log.Printf("站点返回 HTTP %d，%s 后重试: %s", status, wait.Round(time.Second), target)
		if err := sleepContext(ctx, wait); err != nil {
			return nil, false, err
		}
	}
	return nil, false, fmt.Errorf("站点请求重试耗尽: %s", target)
}

// sleepContext 等待指定时长，并在上下文取消时立即返回
// ctx 用于取消等待
// duration 是等待时长
func sleepContext(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

// requestTarget 返回 robots 匹配所需的路径和查询字符串
// parsed 是待请求的 URL
func requestTarget(parsed *url.URL) string {
	target := parsed.EscapedPath()
	if target == "" {
		target = "/"
	}
	if parsed.RawQuery != "" {
		target += "?" + parsed.RawQuery
	}
	return target
}

// parseRecent 从列表页 HTML 解析截图卡片，并返回所有截图及站点末页页码
// body 是列表页的完整 HTML
// base 是用于校验同站链接并生成原图地址的站点根 URL
func parseRecent(body []byte, base *url.URL) ([]crawlShot, int, error) {
	document, err := html.Parse(bytes.NewReader(body))
	if err != nil {
		return nil, 0, fmt.Errorf("解析列表页 HTML: %w", err)
	}
	cards := findElements(document, func(node *html.Node) bool {
		return node.Type == html.ElementNode && hasClass(node, "card")
	})
	shots := make([]crawlShot, 0, len(cards))
	for _, card := range cards {
		link := firstElement(card, func(node *html.Node) bool {
			if node.Type != html.ElementNode || node.Data != "a" {
				return false
			}
			href := attribute(node, "href")
			resolved := resolveSameSite(href, base)
			return resolved != nil && shotDetailPattern.MatchString(resolved.Path)
		})
		images := findElements(card, func(node *html.Node) bool {
			return node.Type == html.ElementNode && node.Data == "img"
		})
		if link == nil && len(images) == 0 {
			continue
		}
		if link == nil {
			return nil, 0, fmt.Errorf("截图卡片缺少详情页链接")
		}
		resolvedDetail := resolveSameSite(attribute(link, "href"), base)
		match := shotDetailPattern.FindStringSubmatch(resolvedDetail.Path)
		if len(match) != 2 {
			return nil, 0, fmt.Errorf("无法识别的详情页路径: %s", attribute(link, "href"))
		}
		imageID := match[1]
		folder := imageID[len(imageID)-2:]
		var thumbnail *html.Node
		oldLayout := false
		for _, candidate := range images {
			resolved := resolveSameSite(attribute(candidate, "src"), base)
			if resolved == nil {
				continue
			}
			if resolved.Path == fmt.Sprintf("/uploads/legacy/%s/%s.1200.jpg", folder, imageID) {
				thumbnail = candidate
				oldLayout = true
				break
			}
			if resolved.Path == fmt.Sprintf("/uploads/%s/%s.720p.jpg", folder, imageID) {
				thumbnail = candidate
				break
			}
		}
		if thumbnail == nil {
			return nil, 0, fmt.Errorf("无法识别截图 %s 的缩略图路径", imageID)
		}
		var subtitle string
		if alt, ok := lookupAttribute(thumbnail, "alt"); ok {
			subtitle = alt
		} else {
			paragraph := firstElement(card, func(node *html.Node) bool {
				if node.Type != html.ElementNode || node.Data != "p" {
					return false
				}
				return hasAncestorWithClass(node, card, "card-body")
			})
			if paragraph == nil {
				return nil, 0, fmt.Errorf("截图 %s 缺少字幕字段", imageID)
			}
			subtitle = strings.TrimSpace(textContent(paragraph))
		}
		imagePath := fmt.Sprintf("/uploads/%s/%s.1080p.jpg", folder, imageID)
		if oldLayout {
			imagePath = fmt.Sprintf("/uploads/legacy/%s/%s.1200.jpg", folder, imageID)
		}
		imageURL := base.ResolveReference(&url.URL{Path: imagePath}).String()
		shots = append(shots, crawlShot{ID: imageID, Subtitle: subtitle, OldLayout: oldLayout, ImageURL: imageURL})
	}
	if len(shots) == 0 {
		return nil, 0, fmt.Errorf("列表页没有解析到任何截图卡片")
	}

	pagination := firstElement(document, func(node *html.Node) bool {
		return node.Type == html.ElementNode && hasClass(node, "pagination")
	})
	if pagination == nil {
		return nil, 0, fmt.Errorf("列表页缺少分页容器，拒绝推断已经抓完")
	}
	anchors := findElements(pagination, func(node *html.Node) bool {
		return node.Type == html.ElementNode && node.Data == "a"
	})
	lastPage := 0
	for _, anchor := range anchors {
		resolved := resolveSameSite(attribute(anchor, "href"), base)
		if resolved == nil {
			continue
		}
		match := recentPagePattern.FindStringSubmatch(resolved.Path)
		if len(match) != 2 {
			continue
		}
		page, err := strconv.Atoi(match[1])
		if err == nil && page > lastPage {
			lastPage = page
		}
	}
	if lastPage == 0 {
		return nil, 0, fmt.Errorf("列表页没有解析到分页链接，拒绝推断已经抓完")
	}
	return shots, lastPage, nil
}

// resolveSameSite 把相对链接解析为绝对 URL，只接受与站点根同协议同主机的地址
// raw 是 HTML 属性中的链接
// base 是站点根 URL
func resolveSameSite(raw string, base *url.URL) *url.URL {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return nil
	}
	reference, err := url.Parse(raw)
	if err != nil {
		return nil
	}
	resolved := base.ResolveReference(reference)
	if !strings.EqualFold(resolved.Scheme, base.Scheme) || !strings.EqualFold(resolved.Host, base.Host) {
		return nil
	}
	return resolved
}

// findElements 深度优先查找所有满足 predicate 的节点
// root 是搜索起点
// predicate 判断节点是否匹配
func findElements(root *html.Node, predicate func(*html.Node) bool) []*html.Node {
	result := make([]*html.Node, 0)
	var walk func(*html.Node)
	walk = func(node *html.Node) {
		if predicate(node) {
			result = append(result, node)
		}
		for child := node.FirstChild; child != nil; child = child.NextSibling {
			walk(child)
		}
	}
	walk(root)
	return result
}

// firstElement 返回深度优先顺序下第一个满足条件的节点
// root 是搜索起点
// predicate 判断节点是否匹配
func firstElement(root *html.Node, predicate func(*html.Node) bool) *html.Node {
	if predicate(root) {
		return root
	}
	for child := root.FirstChild; child != nil; child = child.NextSibling {
		if found := firstElement(child, predicate); found != nil {
			return found
		}
	}
	return nil
}

// hasClass 判断节点 class 属性中是否包含指定类名
// node 是待检查节点
// class 是完整类名
func hasClass(node *html.Node, class string) bool {
	for _, value := range strings.Fields(attribute(node, "class")) {
		if value == class {
			return true
		}
	}
	return false
}

// hasAncestorWithClass 判断节点在到达 stop 之前是否有带指定 class 的祖先
// node 是起始节点
// stop 是搜索上界，不包含自身检查
// class 是完整类名
func hasAncestorWithClass(node, stop *html.Node, class string) bool {
	for current := node.Parent; current != nil && current != stop; current = current.Parent {
		if current.Type == html.ElementNode && hasClass(current, class) {
			return true
		}
	}
	return false
}

// attribute 返回元素指定属性的值，属性不存在时返回空字符串
// node 是待查询节点
// key 是属性名
func attribute(node *html.Node, key string) string {
	value, _ := lookupAttribute(node, key)
	return value
}

// lookupAttribute 查询属性并区分属性缺失与值为空字符串
// node 是待查询节点
// key 是属性名
func lookupAttribute(node *html.Node, key string) (string, bool) {
	for _, attr := range node.Attr {
		if attr.Key == key {
			return attr.Val, true
		}
	}
	return "", false
}

// textContent 递归拼接节点下所有文本节点的内容
// node 是文本搜索起点
func textContent(node *html.Node) string {
	if node.Type == html.TextNode {
		return node.Data
	}
	var builder strings.Builder
	for child := node.FirstChild; child != nil; child = child.NextSibling {
		builder.WriteString(textContent(child))
	}
	return builder.String()
}

// robotsRule 是 robots.txt 中的一条 Allow 或 Disallow 规则
type robotsRule struct {
	// allow 为 true 表示 Allow，否则表示 Disallow
	allow bool
	// pattern 是路径模式，支持 * 通配符和末尾 $
	pattern string
}

// robotsGroups 是某个 User-agent 组解析后的规则集合
type robotsGroup struct {
	// agents 是该组适用的 User-agent 值
	agents []string
	// rules 是该组的 Allow 和 Disallow 规则
	rules []robotsRule
	// crawlDelay 是该组的 Crawl-delay 秒数
	crawlDelay time.Duration
}

// robotsRules 是最终生效的规则集合
type robotsRules struct {
	// rules 是合并匹配组后的规则
	rules []robotsRule
	// crawlDelay 是合并匹配组后的抓取延迟
	crawlDelay time.Duration
}

// parseRobots 解析 robots.txt 并选取适用于指定 User-agent 的规则组
// body 是 robots.txt 内容
// userAgent 是完整 User-Agent，用于按产品名匹配规则组
func parseRobots(body []byte, userAgent string) robotsRules {
	groups := make([]robotsGroup, 0)
	current := robotsGroup{}
	hasDirective := false
	finishGroup := func() {
		if len(current.agents) > 0 {
			groups = append(groups, current)
		}
		current = robotsGroup{}
		hasDirective = false
	}
	for _, rawLine := range strings.Split(string(body), "\n") {
		line := rawLine
		if index := strings.IndexByte(line, '#'); index >= 0 {
			line = line[:index]
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		key, value, found := strings.Cut(line, ":")
		if !found {
			continue
		}
		key = strings.ToLower(strings.TrimSpace(key))
		value = strings.TrimSpace(value)
		switch key {
		case "user-agent":
			if hasDirective {
				finishGroup()
			}
			if value != "" {
				current.agents = append(current.agents, value)
			}
		case "allow", "disallow":
			hasDirective = true
			if len(current.agents) == 0 {
				continue
			}
			if value == "" {
				// 空 Disallow 表示允许所有路径，空 Allow 没有实际作用
				continue
			}
			current.rules = append(current.rules, robotsRule{allow: key == "allow", pattern: value})
		case "crawl-delay":
			hasDirective = true
			if seconds, err := strconv.ParseFloat(value, 64); err == nil && seconds >= 0 {
				current.crawlDelay = time.Duration(seconds * float64(time.Second))
			}
		default:
			hasDirective = true
		}
	}
	finishGroup()

	product := strings.ToLower(strings.SplitN(userAgent, "/", 2)[0])
	selected := make([]robotsGroup, 0)
	wildcard := make([]robotsGroup, 0)
	for _, group := range groups {
		matched := false
		isWildcard := false
		for _, agent := range group.agents {
			agent = strings.ToLower(strings.TrimSpace(agent))
			if agent == "*" {
				isWildcard = true
			}
			agentProduct := strings.SplitN(agent, "/", 2)[0]
			if agent != "*" && agentProduct == product {
				matched = true
			}
		}
		if matched {
			selected = append(selected, group)
		} else if isWildcard {
			wildcard = append(wildcard, group)
		}
	}
	if len(selected) == 0 {
		selected = wildcard
	}
	result := robotsRules{}
	for _, group := range selected {
		result.rules = append(result.rules, group.rules...)
		if group.crawlDelay > result.crawlDelay {
			result.crawlDelay = group.crawlDelay
		}
	}
	return result
}

// allowed 判断路径是否被 robots 规则允许，最长匹配优先且同长度 Allow 优先
// target 是包含可选查询字符串的请求路径
func (r robotsRules) allowed(target string) bool {
	bestLength := -1
	allowed := true
	for _, rule := range r.rules {
		if !robotsPatternMatches(rule.pattern, target) {
			continue
		}
		if len(rule.pattern) > bestLength || len(rule.pattern) == bestLength && rule.allow {
			bestLength = len(rule.pattern)
			allowed = rule.allow
		}
	}
	return allowed
}

// robotsPatternMatches 匹配支持 * 通配符和末尾 $ 锚点的 robots 路径模式
// pattern 是规则中的模式
// target 是待匹配的路径
func robotsPatternMatches(pattern, target string) bool {
	anchored := strings.HasSuffix(pattern, "$")
	if anchored {
		pattern = strings.TrimSuffix(pattern, "$")
	} else {
		// 没有 $ 锚点的 robots 规则按前缀语义匹配，等价于在末尾补一个任意长度通配符
		pattern += "*"
	}
	patternIndex, targetIndex := 0, 0
	starIndex, retryTarget := -1, 0
	for targetIndex < len(target) {
		switch {
		case patternIndex < len(pattern) && pattern[patternIndex] == target[targetIndex]:
			patternIndex++
			targetIndex++
		case patternIndex < len(pattern) && pattern[patternIndex] == '*':
			starIndex = patternIndex
			retryTarget = targetIndex
			patternIndex++
		case starIndex >= 0:
			// 当前分支无法继续时回退到上一个 *，让它多吞一个字节再尝试
			retryTarget++
			targetIndex = retryTarget
			patternIndex = starIndex + 1
		default:
			return false
		}
	}
	for patternIndex < len(pattern) && pattern[patternIndex] == '*' {
		patternIndex++
	}
	return patternIndex == len(pattern)
}
