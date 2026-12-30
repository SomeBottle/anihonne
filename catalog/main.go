// catalog 包实现 AniHonne 的站点同步、legacy 数据导入、标注测试、删除和索引优化命令行
package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
)

// main 是 catalog 命令的进程入口，按操作系统约定返回退出码
func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	os.Exit(runCLI(ctx, os.Args[1:], os.Stdout, os.Stderr))
}

// runCLI 解析 catalog 子命令并分派到对应实现
// ctx 用于向抓取、模型调用和数据库操作传递取消信号
// args 是不含程序名的命令行参数
// stdout 和 stderr 分别接收普通结果和错误/用法文本
func runCLI(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		printCatalogUsage(stderr)
		return 2
	}
	if args[0] == "-h" || args[0] == "--help" || args[0] == "help" {
		printCatalogUsage(stdout)
		return 0
	}
	command := args[0]
	switch command {
	case "sync":
		return runSyncCommand(ctx, args[1:], stderr)
	case "import-legacy":
		return runImportCommand(ctx, args[1:], stderr)
	case "delete":
		return runDeleteCommand(ctx, args[1:], stdout, stderr)
	case "optimize":
		return runOptimizeCommand(ctx, args[1:], stderr)
	case "annotate":
		return runAnnotateCommand(ctx, args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "未知子命令: %s\n\n", command)
		printCatalogUsage(stderr)
		return 2
	}
}

// printCatalogUsage 输出 catalog 顶层子命令帮助
// writer 是帮助文本的目标输出
func printCatalogUsage(writer io.Writer) {
	fmt.Fprintln(writer, "AniHonne catalog — 动画截图编目工具")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "用法:")
	fmt.Fprintln(writer, "  catalog sync [参数]           从 animeshot 增量同步并构建索引")
	fmt.Fprintln(writer, "  catalog import-legacy [参数]  导入下载脚本产生的本地数据")
	fmt.Fprintln(writer, "  catalog delete [参数] IMAGE_ID [IMAGE_ID ...]")
	fmt.Fprintln(writer, "  catalog optimize [参数]       优化 FTS5 全文索引")
	fmt.Fprintln(writer, "  catalog annotate [参数] IMAGE_PATH  测试模型标注并输出结果")
	fmt.Fprintln(writer)
	fmt.Fprintln(writer, "每个子命令都支持 -h/--help 查看全部参数，环境变量 ANIHONNE_* 可以覆盖默认配置")
}

// runSyncCommand 处理 catalog sync 子命令的参数解析和执行
// ctx 用于向同步过程传递取消信号
// args 是该子命令的参数
// stderr 用于输出参数错误
func runSyncCommand(ctx context.Context, args []string, stderr io.Writer) int {
	cfg, err := newConfigFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "catalog sync: %v\n", err)
		return 1
	}
	options := defaultSyncOptions()
	fs := flag.NewFlagSet("catalog sync", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registerConfigFlags(fs, cfg)
	registerSyncFlags(fs, &options)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: catalog sync [参数]")
		fs.PrintDefaults()
	}
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "catalog sync 不接受位置参数: %v\n", fs.Args())
		return 2
	}
	if err := cfg.normalizePaths(); err != nil {
		fmt.Fprintf(stderr, "catalog sync: %v\n", err)
		return 1
	}
	if err := runSync(ctx, cfg, options); err != nil {
		fmt.Fprintf(stderr, "catalog sync: %v\n", err)
		return 1
	}
	return 0
}

// runImportCommand 处理 catalog import-legacy 子命令的参数解析和执行
// ctx 用于向导入过程传递取消信号
// args 是该子命令的参数
// stderr 用于输出参数错误
func runImportCommand(ctx context.Context, args []string, stderr io.Writer) int {
	cfg, err := newConfigFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "catalog import-legacy: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("catalog import-legacy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registerConfigFlags(fs, cfg)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: catalog import-legacy [参数]")
		fs.PrintDefaults()
	}
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "catalog import-legacy 不接受位置参数: %v\n", fs.Args())
		return 2
	}
	if err := cfg.normalizePaths(); err != nil {
		fmt.Fprintf(stderr, "catalog import-legacy: %v\n", err)
		return 1
	}
	if err := runImport(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "catalog import-legacy: %v\n", err)
		return 1
	}
	return 0
}

// runOptimizeCommand 处理 catalog optimize 子命令的参数解析和执行
// ctx 用于向数据库操作传递取消信号
// args 是该子命令的参数
// stderr 用于输出参数错误
func runOptimizeCommand(ctx context.Context, args []string, stderr io.Writer) int {
	cfg, err := newConfigFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "catalog optimize: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("catalog optimize", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registerConfigFlags(fs, cfg)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: catalog optimize [参数]")
		fs.PrintDefaults()
	}
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() != 0 {
		fmt.Fprintf(stderr, "catalog optimize 不接受位置参数: %v\n", fs.Args())
		return 2
	}
	if err := cfg.normalizePaths(); err != nil {
		fmt.Fprintf(stderr, "catalog optimize: %v\n", err)
		return 1
	}
	if err := runOptimize(ctx, cfg); err != nil {
		fmt.Fprintf(stderr, "catalog optimize: %v\n", err)
		return 1
	}
	return 0
}

// runDeleteCommand 处理 catalog delete 子命令的参数解析和执行
// ctx 用于向数据库和存储清理传递取消信号
// args 是该子命令的参数
// stdout 和 stderr 分别用于预览/删除结果和参数错误
func runDeleteCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cfg, err := newConfigFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "catalog delete: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("catalog delete", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registerConfigFlags(fs, cfg)
	dryRun := fs.Bool("dry-run", false, "只预览将删除的条目，不修改任何数据")
	deleteMeta := fs.Bool("delete-meta", false, "同时从本地 ids.comma 与 metadata map.json 中移除")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: catalog delete [参数] IMAGE_ID [IMAGE_ID ...]")
		fs.PrintDefaults()
	}
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() == 0 {
		fmt.Fprintln(stderr, "catalog delete: 至少需要一个 IMAGE_ID")
		return 2
	}
	if err := cfg.normalizePaths(); err != nil {
		fmt.Fprintf(stderr, "catalog delete: %v\n", err)
		return 1
	}
	if err := runDelete(ctx, cfg, *dryRun, *deleteMeta, fs.Args(), stdout); err != nil {
		fmt.Fprintf(stderr, "catalog delete: %v\n", err)
		return 1
	}
	return 0
}

// parseFlags 调用 flag 解析并统一将 -h/--help 视为正常退出
// fs 是子命令的参数集合
// args 是待解析的参数
// 返回值 done 为 true 时调用方应立即返回 code
func parseFlags(fs *flag.FlagSet, args []string) (code int, done bool) {
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0, true
		}
		return 2, true
	}
	return 0, false
}
