// search 包实现 AniHonne 的只读查询 HTTP 服务
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"anihonne/internal/database"
)

// main 是 search HTTP 服务的进程入口，负责信号监听和退出码
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(runSearchCLI(ctx, os.Args[1:], os.Stderr))
}

// runSearchCLI 解析 search 命令行、校验配置并启动 HTTP 服务
// ctx 在收到中断信号时被取消，用于触发优雅关闭
// args 是不含程序名的命令行参数
// stderr 用于输出帮助和参数错误
func runSearchCLI(ctx context.Context, args []string, stderr io.Writer) int {
	cfg, err := loadConfigFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "search: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("search", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registerFlags(fs, cfg)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: search [参数]")
		fmt.Fprintln(stderr, "启动 AniHonne 搜索 HTTP 服务，主要配置可通过 ANIHONNE_* 环境变量提供")
		fs.PrintDefaults()
	}
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "search 不接受位置参数: %v\n", fs.Args())
		return 2
	}
	if err := cfg.finalize(); err != nil {
		fmt.Fprintf(stderr, "search: %v\n", err)
		return 1
	}
	if err := serve(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "search: %v\n", err)
		return 1
	}
	return 0
}

// serve 打开只读数据库并运行可优雅关闭的 HTTP 服务
// ctx 被取消时停止接受新连接并在十秒内等待进行中的请求结束
// cfg 是已经通过 finalize 校验的服务配置
func serve(ctx context.Context, cfg *config) error {
	db, err := database.OpenSearch(ctx, cfg.DBFile)
	if err != nil {
		return err
	}
	defer db.Close()
	// 在开始监听前加载 jieba 词典，避免首个查询承担一次性初始化延迟
	warmupStarted := time.Now()
	if err := database.WarmupJieba(ctx, db); err != nil {
		return err
	}
	log.Printf("jieba 分词词典预热完成，耗时 %s", time.Since(warmupStarted).Round(time.Millisecond))
	handler := newAPI(cfg, db)
	listener, err := net.Listen("tcp", cfg.ListenAddr)
	if err != nil {
		return fmt.Errorf("监听 %s: %w", cfg.ListenAddr, err)
	}
	server := &http.Server{
		Handler:           handler,
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       15 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       120 * time.Second,
		MaxHeaderBytes:    1 << 20,
	}
	serveErrors := make(chan error, 1)
	go func() {
		serveErrors <- server.Serve(listener)
	}()
	log.Printf("AniHonne search 服务开始监听 %s", listener.Addr())

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			_ = server.Close()
			return fmt.Errorf("关闭 HTTP 服务: %w", err)
		}
		serveErr := <-serveErrors
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return fmt.Errorf("HTTP 服务异常退出: %w", serveErr)
		}
		log.Printf("AniHonne search 服务已停止")
		return nil
	case err := <-serveErrors:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("HTTP 服务异常退出: %w", err)
	}
}
