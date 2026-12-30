package main

import (
	"bytes"
	"context"
	"strings"
	"testing"
)

// TestRunCLIHelpAndUnknownCommand 验证顶层帮助和未知子命令的退出码与输出
func TestRunCLIHelpAndUnknownCommand(t *testing.T) {
	var stdout, stderr bytes.Buffer
	if code := runCLI(context.Background(), []string{"--help"}, &stdout, &stderr); code != 0 {
		t.Fatalf("--help 退出码 = %d", code)
	}
	if !strings.Contains(stdout.String(), "catalog sync") || !strings.Contains(stdout.String(), "catalog import-legacy") {
		t.Fatalf("帮助文本缺少子命令: %s", stdout.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI(context.Background(), nil, &stdout, &stderr); code != 2 {
		t.Fatalf("无参数退出码 = %d，期望 2", code)
	}
	if !strings.Contains(stderr.String(), "用法:") {
		t.Fatalf("无参数时应输出用法: %s", stderr.String())
	}
	stdout.Reset()
	stderr.Reset()
	if code := runCLI(context.Background(), []string{"unknown"}, &stdout, &stderr); code != 2 {
		t.Fatalf("未知子命令退出码 = %d，期望 2", code)
	}
	if !strings.Contains(stderr.String(), "未知子命令") {
		t.Fatalf("未知子命令错误信息不明确: %s", stderr.String())
	}
}

// TestSubcommandHelp 验证各子命令的 -h 返回成功并输出参数说明
func TestSubcommandHelp(t *testing.T) {
	for _, command := range []string{"sync", "import-legacy", "delete", "optimize", "annotate"} {
		var stderr bytes.Buffer
		if code := runCLI(context.Background(), []string{command, "-h"}, &bytes.Buffer{}, &stderr); code != 0 {
			t.Errorf("%s -h 退出码 = %d，stderr=%s", command, code, stderr.String())
			continue
		}
		if !strings.Contains(stderr.String(), "用法: catalog "+command) {
			t.Errorf("%s 帮助缺少用法: %s", command, stderr.String())
		}
	}
}
