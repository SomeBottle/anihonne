package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log"
	"os"
	"strings"
	"time"

	"anihonne/internal/database"
)

// runAnnotateCommand 处理 catalog annotate 子命令的参数解析和执行
// ctx 用于取消模型请求和已有标签查询
// args 是该子命令的参数
// stdout 接收规范化后的标注 JSON 或 REJECTED
// stderr 接收参数错误
func runAnnotateCommand(ctx context.Context, args []string, stdout, stderr io.Writer) int {
	cfg, err := newConfigFromEnv()
	if err != nil {
		fmt.Fprintf(stderr, "catalog annotate: %v\n", err)
		return 1
	}
	fs := flag.NewFlagSet("catalog annotate", flag.ContinueOnError)
	fs.SetOutput(stderr)
	registerConfigFlags(fs, cfg)
	subtitle := fs.String("subtitle", "", "图像对应的字幕（必填）")
	fs.Usage = func() {
		fmt.Fprintln(stderr, "用法: catalog annotate [参数] IMAGE_PATH")
		fs.PrintDefaults()
	}
	if code, done := parseFlags(fs, args); done {
		return code
	}
	if fs.NArg() != 1 {
		fmt.Fprintln(stderr, "catalog annotate: 需要一个 IMAGE_PATH")
		return 2
	}
	if strings.TrimSpace(*subtitle) == "" {
		fmt.Fprintln(stderr, "catalog annotate: 必须通过 --subtitle 指定非空字幕")
		return 2
	}
	if err := cfg.normalizePaths(); err != nil {
		fmt.Fprintf(stderr, "catalog annotate: %v\n", err)
		return 1
	}
	// 命令运行日志和模型重试信息通过标准 logger 输出，这里统一接到调用方提供的 stderr
	previousLogOutput := log.Writer()
	log.SetOutput(stderr)
	defer log.SetOutput(previousLogOutput)
	if err := runAnnotate(ctx, cfg, fs.Arg(0), *subtitle, stdout); err != nil {
		fmt.Fprintf(stderr, "catalog annotate: %v\n", err)
		return 1
	}
	return 0
}

// runAnnotate 读取一张图像并调用模型标注，把结果写到 stdout，不写入数据库或图像存储
// ctx 用于取消数据库查询和模型请求
// cfg 是已经解析好路径的配置
// imagePath 是待标注图像的本地路径
// subtitle 是发送给模型的字幕
// stdout 接收规范化后的标注 JSON 或 REJECTED
func runAnnotate(ctx context.Context, cfg *config, imagePath, subtitle string, stdout io.Writer) error {
	if err := cfg.validateModel(); err != nil {
		return err
	}

	imageFile, err := os.Open(imagePath)
	if err != nil {
		return fmt.Errorf("打开图像文件: %w", err)
	}
	defer imageFile.Close()
	info, err := imageFile.Stat()
	if err != nil {
		return fmt.Errorf("读取图像文件信息: %w", err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("图像路径不是普通文件: %s", imagePath)
	}
	if info.Size() > maxImageBytes {
		return fmt.Errorf("图像文件超过 %d 字节", maxImageBytes)
	}
	original, err := io.ReadAll(io.LimitReader(imageFile, maxImageBytes+1))
	if err != nil {
		return fmt.Errorf("读取图像文件: %w", err)
	}
	if len(original) > maxImageBytes {
		return fmt.Errorf("图像文件超过 %d 字节", maxImageBytes)
	}
	prepared, err := prepareModelImage(original, cfg.Model.ImageShortSide, cfg.Model.ImageQuality)
	if err != nil {
		return fmt.Errorf("预处理图像: %w", err)
	}

	var db *sql.DB
	if _, statErr := os.Stat(cfg.DBFile); statErr == nil {
		db, err = database.OpenSearch(ctx, cfg.DBFile)
		if err != nil {
			return fmt.Errorf("以只读方式打开数据库: %w", err)
		}
		defer db.Close()
	} else if !errors.Is(statErr, os.ErrNotExist) {
		return fmt.Errorf("检查数据库文件: %w", statErr)
	} else {
		log.Printf("未找到数据库文件，按没有已有标签处理: %s", cfg.DBFile)
	}

	client, err := newModelClient(cfg, db)
	if err != nil {
		return err
	}
	started := time.Now()
	decision, err := client.annotate(ctx, prepared, subtitle)
	if err != nil {
		return err
	}
	log.Printf("模型调用统计：耗时 %s，原图 %d 字节，送入模型 %d 字节",
		time.Since(started).Round(time.Millisecond), len(original), len(prepared))
	if decision.Usage != nil {
		log.Printf("模型 token 用量：prompt_tokens=%d，completion_tokens=%d，total_tokens=%d",
			decision.Usage.PromptTokens, decision.Usage.CompletionTokens, decision.Usage.TotalTokens)
	} else {
		log.Printf("模型未返回 token 用量")
	}

	if decision.Rejected {
		if _, err := fmt.Fprintln(stdout, "REJECTED"); err != nil {
			return fmt.Errorf("写出标注结果: %w", err)
		}
		return nil
	}
	encoded, err := json.MarshalIndent(decision.Normalized, "", "  ")
	if err != nil {
		return fmt.Errorf("编码标注结果: %w", err)
	}
	if _, err := fmt.Fprintf(stdout, "%s\n", encoded); err != nil {
		return fmt.Errorf("写出标注结果: %w", err)
	}
	return nil
}
