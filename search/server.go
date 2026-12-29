package main

import (
	"database/sql"
	"encoding/json"
	"log"
	"math"
	"net/http"
	"runtime/debug"
	"strconv"
	"time"
)

// apiResponse 是所有 search 接口统一的顶层响应结构
type apiResponse struct {
	// Msg 是给调用方阅读的结果说明
	Msg string `json:"msg"`
	// Data 是业务数据，失败时始终为空对象
	Data any `json:"data"`
}

// pagination 是两个分页接口共用的分页信息
type pagination struct {
	// Page 是当前页码
	Page int `json:"page"`
	// HasMore 表示后面是否还有下一页
	HasMore bool `json:"has_more"`
}

// tag 是响应中返回的标签信息
type tag struct {
	// ID 是标签主键
	ID int64 `json:"id"`
	// Type 是标签类型
	Type string `json:"type"`
	// Label 是规范化后的标签文本
	Label string `json:"label"`
	// UsageCount 是该标签当前关联的截图数量
	UsageCount int64 `json:"usage_count"`
}

// api 持有处理请求所需的数据库、配置和限频器
type api struct {
	// cfg 是只读服务配置
	cfg *config
	// db 是只读 SQLite 连接池
	db *sql.DB
	// limiter 是 query 与 tags 两个接口共享的限频器
	limiter *rateLimiter
}

// newAPI 创建 search HTTP 处理器
// cfg 是已经通过 finalize 校验的配置
// db 是只读数据库连接池
func newAPI(cfg *config, db *sql.DB) *api {
	return &api{cfg: cfg, db: db, limiter: newRateLimiter(cfg.QueryRateLimit, cfg.window())}
}

// ServeHTTP 是 search 服务的总入口，按路径和 HTTP 方法分派并统一输出 JSON 错误
// w 是响应写入器
// r 是当前 HTTP 请求
func (a *api) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	defer func() {
		if recovered := recover(); recovered != nil {
			log.Printf("处理 %s %s 时发生 panic: %v\n%s", r.Method, r.URL.Path, recovered, debug.Stack())
			writeAPIError(w, http.StatusInternalServerError, "服务内部错误")
		}
	}()
	switch r.URL.Path {
	case "/v1/query":
		if r.Method != http.MethodPost {
			w.Header().Set("Allow", http.MethodPost)
			writeAPIError(w, http.StatusMethodNotAllowed, "该接口仅支持 POST 请求")
			return
		}
		if !a.allow(w, r) {
			return
		}
		a.handleQuery(w, r)
	case "/v1/tags":
		if r.Method != http.MethodGet {
			w.Header().Set("Allow", http.MethodGet)
			writeAPIError(w, http.StatusMethodNotAllowed, "该接口仅支持 GET 请求")
			return
		}
		if !a.allow(w, r) {
			return
		}
		a.handleTags(w, r)
	default:
		writeAPIError(w, http.StatusNotFound, "接口不存在")
	}
}

// allow 为一次查询请求尝试占用共享限频窗口，超限时写出 429 响应
// w 是响应写入器
// r 是用于获取对端地址的当前请求
func (a *api) allow(w http.ResponseWriter, r *http.Request) bool {
	allowed, retryAfter := a.limiter.allow(r.RemoteAddr, time.Now())
	if allowed {
		return true
	}
	seconds := int(math.Ceil(retryAfter.Seconds()))
	if seconds < 1 {
		seconds = 1
	}
	w.Header().Set("Retry-After", strconv.Itoa(seconds))
	writeAPIError(w, http.StatusTooManyRequests, "请求过于频繁，请稍后再试")
	return false
}

// writeAPISuccess 写出 HTTP 200 的标准成功响应
// w 是响应写入器
// data 是具体业务数据
func writeAPISuccess(w http.ResponseWriter, data any) {
	writeJSON(w, http.StatusOK, apiResponse{Msg: "OK", Data: data})
}

// writeAPIError 写出带指定状态码和空数据对象的失败响应
// w 是响应写入器
// status 是 HTTP 状态码
// message 是错误说明
func writeAPIError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, apiResponse{Msg: message, Data: struct{}{}})
}

// writeJSON 序列化整个响应后一次性写出，保证响应是合法 JSON 且包含换行
// w 是响应写入器
// status 是 HTTP 状态码
// payload 是顶层响应结构
func writeJSON(w http.ResponseWriter, status int, payload apiResponse) {
	encoded, err := json.Marshal(payload)
	if err != nil {
		log.Printf("编码 HTTP 响应失败: %v", err)
		http.Error(w, `{"msg":"服务内部错误","data":{}}`, http.StatusInternalServerError)
		return
	}
	encoded = append(encoded, '\n')
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(status)
	if _, err := w.Write(encoded); err != nil {
		log.Printf("写出 HTTP 响应失败: %v", err)
	}
}
