package main

import (
	"context"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestServeStartsAnswersAndShutsDown 验证真实 HTTP 监听器能够启动、响应请求并在取消上下文后优雅退出
func TestServeStartsAnswersAndShutsDown(t *testing.T) {
	fixture := newSearchFixture(t, nil)
	insertTagForTest(t, fixture.writer, "emotions", "开心", 1)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := listener.Addr().String()
	_ = listener.Close()
	fixture.cfg.ListenAddr = addr

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- serve(ctx, fixture.cfg) }()

	client := &http.Client{Timeout: time.Second}
	target := "http://" + addr + "/v1/tags?t=emotions"
	var response *http.Response
	deadline := time.Now().Add(20 * time.Second)
	for {
		response, err = client.Get(target)
		if err == nil {
			break
		}
		if time.Now().After(deadline) {
			cancel()
			<-done
			t.Fatalf("HTTP 服务未在预期时间内启动: %v", err)
		}
		time.Sleep(20 * time.Millisecond)
	}
	body, readErr := io.ReadAll(response.Body)
	_ = response.Body.Close()
	if readErr != nil || response.StatusCode != http.StatusOK || !strings.Contains(string(body), `"label":"开心"`) {
		cancel()
		<-done
		t.Fatalf("HTTP 响应不符合预期: status=%d body=%s err=%v", response.StatusCode, body, readErr)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve 优雅退出失败: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("取消上下文后 serve 未在 5 秒内退出")
	}
}
