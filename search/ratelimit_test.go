package main

import (
	"net/http"
	"testing"
	"time"
)

// TestRateLimiterSlidingWindow 使用注入时钟验证滑动窗口、IP 去端口与过期释放
func TestRateLimiterSlidingWindow(t *testing.T) {
	limiter := newRateLimiter(2, time.Minute)
	base := time.Unix(1_700_000_000, 0)
	if allowed, _ := limiter.allow("192.0.2.1:1111", base); !allowed {
		t.Fatal("第一次请求应放行")
	}
	if allowed, _ := limiter.allow("192.0.2.1:2222", base.Add(10*time.Second)); !allowed {
		t.Fatal("同 IP 不同端口应共享窗口，第二次请求应放行")
	}
	if allowed, retryAfter := limiter.allow("192.0.2.1:3333", base.Add(20*time.Second)); allowed {
		t.Fatal("窗口内第三次请求应被拒绝")
	} else if retryAfter != 40*time.Second {
		t.Fatalf("retryAfter = %s，期望 40s", retryAfter)
	}
	if allowed, _ := limiter.allow("192.0.2.2:1111", base.Add(20*time.Second)); !allowed {
		t.Fatal("另一个 IP 应拥有独立配额")
	}
	// 第一条在 base+60s 到期，base+10s 的请求仍在窗口内
	if allowed, _ := limiter.allow("192.0.2.1:4444", base.Add(60*time.Second)); !allowed {
		t.Fatal("最早一条过期后应重新放行")
	}
	if allowed, retryAfter := limiter.allow("192.0.2.1:5555", base.Add(60*time.Second)); allowed {
		t.Fatal("窗口内仍有两条请求时应拒绝")
	} else if retryAfter != 10*time.Second {
		t.Fatalf("retryAfter = %s，期望 10s", retryAfter)
	}
}

// TestRateLimitSharedAcrossHTTPEndpoints 验证 query 与 tags 共享同一窗口并返回规范化 429 响应
func TestRateLimitSharedAcrossHTTPEndpoints(t *testing.T) {
	fixture := newSearchFixture(t, func(cfg *config) {
		cfg.QueryRateLimit = 2
		cfg.QueryWindowSeconds = 60
	})
	insertSearchShot(t, fixture.writer, seedSearchShot{
		imageID: "doc", imagePath: "pictures/2024/1/doc.jpg", subtitle: "你好", createdAt: 1,
	})
	insertTagForTest(t, fixture.writer, "emotions", "开心", 1)
	remote := "192.0.2.20:1000"
	if recorder := doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/tags?t=emotions", "", remote); recorder.Code != http.StatusOK {
		t.Fatalf("第一个请求应放行: %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder := doJSONRequest(t, fixture.handler, http.MethodPost, "/v1/query", `{}`, remote); recorder.Code != http.StatusOK {
		t.Fatalf("第二个请求应放行: %d %s", recorder.Code, recorder.Body.String())
	}
	recorder := doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/tags?t=emotions", "", remote)
	if recorder.Code != http.StatusTooManyRequests {
		t.Fatalf("第三个请求应返回 429，得到 %d %s", recorder.Code, recorder.Body.String())
	}
	if recorder.Header().Get("Retry-After") == "" {
		t.Fatal("429 响应必须带 Retry-After")
	}
	assertErrorEnvelope(t, recorder, http.StatusTooManyRequests)
	if recorder := doJSONRequest(t, fixture.handler, http.MethodGet, "/v1/tags?t=emotions", "", "192.0.2.21:1000"); recorder.Code != http.StatusOK {
		t.Fatalf("其他 IP 不应被前一 IP 的限频影响: %d", recorder.Code)
	}
}
