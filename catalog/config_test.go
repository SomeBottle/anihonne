package main

import (
	"encoding/json"
	"flag"
	"io"
	"math"
	"path/filepath"
	"strings"
	"testing"
)

// TestParseModelJSONOptions 验证请求头和额外请求体都必须为 JSON 对象，非法值不会被静默接受
func TestParseModelJSONOptions(t *testing.T) {
	headers, err := parseHeaders(`{"X-Org":"demo","Authorization":"Bearer custom"}`)
	if err != nil || headers["X-Org"] != "demo" || headers["Authorization"] != "Bearer custom" {
		t.Fatalf("parseHeaders 合法输入失败: %#v, %v", headers, err)
	}
	if headers, err := parseHeaders("  "); err != nil || len(headers) != 0 {
		t.Fatalf("空 headers 应等效空对象: %#v, %v", headers, err)
	}
	for _, raw := range []string{`[]`, `null`, `"text"`, `{"X":1}`, `{"": "v"}`, `{`} {
		if _, err := parseHeaders(raw); err == nil {
			t.Errorf("parseHeaders(%q) 应失败", raw)
		}
	}
	extra, err := parseExtraBody(`{"top_p":0.9,"response_format":{"type":"json_object"}}`)
	if err != nil {
		t.Fatalf("parseExtraBody 合法输入失败: %v", err)
	}
	if number, ok := extra["top_p"].(json.Number); !ok || number.String() != "0.9" {
		t.Fatalf("extra body 数字应保留为 json.Number: %#v", extra["top_p"])
	}
	for _, raw := range []string{`[]`, `null`, `123`, `"text"`, `{"a":1}{"b":2}`, `{"a":`} {
		if _, err := parseExtraBody(raw); err == nil {
			t.Errorf("parseExtraBody(%q) 应失败", raw)
		}
	}
}

// TestRegisterFlagsCoverAllOverrides 验证所有环境变量对应的命令行参数都能覆盖已有配置
func TestRegisterFlagsCoverAllOverrides(t *testing.T) {
	cfg := &config{
		DataDir: "env-data", DBFile: "env.db", ShotsStorage: "local",
		Model: modelOptions{
			BaseURL: "https://env.example/v1", ModelID: "env-model", APIKey: "env-key",
			HeadersJSON: "{}", ExtraBodyJSON: "{}", TimeoutSeconds: 120, MaxRetries: 3,
			Concurrency: 2, RequestDelayMin: 0.3, RequestDelayMax: 0.4,
			ImageShortSide: 480, ImageQuality: 85, PromptMaxTagsPerType: 120,
		},
	}
	options := defaultSyncOptions()
	fs := flag.NewFlagSet("test", flag.ContinueOnError)
	fs.SetOutput(io.Discard)
	registerConfigFlags(fs, cfg)
	registerSyncFlags(fs, &options)
	err := fs.Parse([]string{
		"--data-dir", "flag-data", "--data-db-file", "flag.db", "--shots-storage", "s3",
		"--shots-storage-s3-endpoint", "https://s3.example", "--shots-storage-s3-region", "region-a",
		"--shots-storage-s3-bucket", "bucket-a", "--shots-storage-s3-access-key", "access-a",
		"--shots-storage-s3-secret-key", "secret-a", "--shots-storage-s3-session-token", "token-a",
		"--shots-storage-s3-path-style-access",
		"--model-base-url", "https://flag.example/v1", "--model-id", "flag-model", "--model-api-key", "flag-key",
		"--model-headers", `{"X-A":"b"}`, "--model-extra-body", `{"top_p":0.8}`,
		"--model-temperature", "0.7", "--model-max-output-tokens", "77", "--model-timeout", "30",
		"--model-max-retries", "4", "--model-concurrency", "3",
		"--model-request-delay-min", "0.5", "--model-request-delay-max", "1.5",
		"--model-image-short-side-px", "256",
		"--model-image-quality", "60", "--model-prompt-max-tags-per-type", "9",
		"--url", "https://site.example/", "--start-page", "2", "--max-pages", "3",
		"--delay-min", "0.1", "--delay-max", "0.2", "--full",
	})
	if err != nil {
		t.Fatalf("解析命令行参数: %v", err)
	}
	if cfg.DataDir != "flag-data" || cfg.DBFile != "flag.db" || cfg.ShotsStorage != "s3" ||
		cfg.S3.Endpoint != "https://s3.example" || cfg.S3.Region != "region-a" || cfg.S3.Bucket != "bucket-a" ||
		cfg.S3.AccessKey != "access-a" || cfg.S3.SecretKey != "secret-a" || cfg.S3.SessionToken != "token-a" ||
		!cfg.S3.PathStyleAccess {
		t.Fatalf("存储命令行参数覆盖不完整: %+v", cfg)
	}
	if cfg.Model.BaseURL != "https://flag.example/v1" || cfg.Model.ModelID != "flag-model" ||
		cfg.Model.APIKey != "flag-key" || cfg.Model.HeadersJSON != `{"X-A":"b"}` ||
		cfg.Model.ExtraBodyJSON != `{"top_p":0.8}` || cfg.Model.Temperature.value != 0.7 ||
		!cfg.Model.Temperature.set || cfg.Model.MaxOutputTokens.value != 77 || !cfg.Model.MaxOutputTokens.set ||
		cfg.Model.TimeoutSeconds != 30 || cfg.Model.MaxRetries != 4 || cfg.Model.Concurrency != 3 ||
		cfg.Model.RequestDelayMin != 0.5 || cfg.Model.RequestDelayMax != 1.5 ||
		cfg.Model.ImageShortSide != 256 || cfg.Model.ImageQuality != 60 || cfg.Model.PromptMaxTagsPerType != 9 {
		t.Fatalf("模型命令行参数覆盖不完整: %+v", cfg.Model)
	}
	if options.URL != "https://site.example/" || options.StartPage != 2 || options.MaxPages != 3 ||
		options.DelayMin != 0.1 || options.DelayMax != 0.2 || !options.Full {
		t.Fatalf("同步命令行参数覆盖不完整: %+v", options)
	}
	if err := options.validate(); err != nil {
		t.Fatal(err)
	}
	if options.URL != "https://site.example" {
		t.Fatalf("validate 后 URL 未规范化: %q", options.URL)
	}
}

// TestOptionalFlagValues 验证可选数值参数能区分未配置和显式配置为 0
func TestOptionalFlagValues(t *testing.T) {
	var number optionalFloat
	if number.set || number.String() != "" {
		t.Fatal("未配置的可选浮点数应保持未设置")
	}
	if err := number.Set("0"); err != nil || !number.set || number.value != 0 {
		t.Fatalf("Set(0) 结果不正确: %+v, %v", number, err)
	}
	if err := number.Set("NaN"); err == nil {
		t.Fatal("NaN 应被拒绝")
	}
	var integer optionalInt
	if err := integer.Set("0"); err != nil || !integer.set || integer.value != 0 {
		t.Fatalf("Set(0) 结果不正确: %+v, %v", integer, err)
	}
	if err := integer.Set("abc"); err == nil {
		t.Fatal("非整数应被拒绝")
	}
}

// TestConfigFromEnvDefaultsAndOverrides 验证环境变量能覆盖默认值，并正确解析 JSON 与可选参数
func TestConfigFromEnvDefaultsAndOverrides(t *testing.T) {
	dataDir := t.TempDir()
	t.Setenv("ANIHONNE_DATA_DIR", dataDir)
	t.Setenv("ANIHONNE_DATA_DB_FILE", "")
	t.Setenv("ANIHONNE_SHOTS_STORAGE", "local")
	t.Setenv("ANIHONNE_SHOTS_STORAGE_S3_PATH_STYLE_ACCESS", "true")
	t.Setenv("ANIHONNE_MODEL_BASE_URL", "http://model.local/v1")
	t.Setenv("ANIHONNE_MODEL_ID", "vl-test")
	t.Setenv("ANIHONNE_MODEL_API_KEY", "secret")
	t.Setenv("ANIHONNE_MODEL_HEADERS", "{}")
	t.Setenv("ANIHONNE_MODEL_EXTRA_BODY", "{}")
	t.Setenv("ANIHONNE_MODEL_TEMPERATURE", "0.25")
	t.Setenv("ANIHONNE_MODEL_MAX_OUTPUT_TOKENS", "500")
	t.Setenv("ANIHONNE_MODEL_TIMEOUT", "9")
	t.Setenv("ANIHONNE_MODEL_MAX_RETRIES", "0")
	t.Setenv("ANIHONNE_MODEL_CONCURRENCY", "4")
	t.Setenv("ANIHONNE_MODEL_REQUEST_DELAY_MIN", "0.25")
	t.Setenv("ANIHONNE_MODEL_REQUEST_DELAY_MAX", "0.75")
	t.Setenv("ANIHONNE_MODEL_IMAGE_SHORT_SIDE_PX", "320")
	t.Setenv("ANIHONNE_MODEL_IMAGE_QUALITY", "70")
	t.Setenv("ANIHONNE_MODEL_PROMPT_MAX_TAGS_PER_TYPE", "30")
	cfg, err := newConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if err := cfg.normalizePaths(); err != nil {
		t.Fatal(err)
	}
	if cfg.DBFile != filepath.Join(dataDir, "db", "anihonne.db") {
		t.Fatalf("默认 DBFile = %q", cfg.DBFile)
	}
	if cfg.Model.Temperature.value != 0.25 || !cfg.Model.Temperature.set ||
		cfg.Model.MaxOutputTokens.value != 500 || !cfg.Model.MaxOutputTokens.set {
		t.Fatalf("可选模型参数未正确解析: %+v", cfg.Model)
	}
	if cfg.Model.TimeoutSeconds != 9 || cfg.Model.MaxRetries != 0 || cfg.Model.Concurrency != 4 ||
		cfg.Model.RequestDelayMin != 0.25 || cfg.Model.RequestDelayMax != 0.75 ||
		cfg.Model.ImageShortSide != 320 || cfg.Model.ImageQuality != 70 || cfg.Model.PromptMaxTagsPerType != 30 {
		t.Fatalf("模型配置 = %+v", cfg.Model)
	}
	if !cfg.S3.PathStyleAccess {
		t.Fatal("S3 path style 布尔环境变量未解析")
	}
	if err := cfg.validateModel(); err != nil {
		t.Fatalf("validateModel: %v", err)
	}
}

// TestModelRequestDelayDefaults 验证未设置延迟环境变量时使用 1 到 3 秒的默认范围
func TestModelRequestDelayDefaults(t *testing.T) {
	t.Setenv("ANIHONNE_MODEL_REQUEST_DELAY_MIN", "")
	t.Setenv("ANIHONNE_MODEL_REQUEST_DELAY_MAX", "")
	cfg, err := newConfigFromEnv()
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Model.RequestDelayMin != 1 || cfg.Model.RequestDelayMax != 3 {
		t.Fatalf("模型请求延迟默认值不正确: min=%v max=%v", cfg.Model.RequestDelayMin, cfg.Model.RequestDelayMax)
	}
}

// TestConfigModelValidation 验证模型 URL、范围、JSON 参数与存储类型的合法性检查
func TestConfigModelValidation(t *testing.T) {
	base := func() *config {
		return &config{
			DataDir: t.TempDir(), ShotsStorage: "local",
			Model: modelOptions{
				BaseURL: "https://model.local/v1", ModelID: "vl", TimeoutSeconds: 5,
				Concurrency: 1, ImageShortSide: 480, ImageQuality: 85,
			},
		}
	}
	if err := base().validateModel(); err != nil {
		t.Fatalf("合法配置不应报错: %v", err)
	}
	mutators := []func(*config){
		func(c *config) { c.Model.BaseURL = "" },
		func(c *config) { c.Model.BaseURL = "model.local" },
		func(c *config) { c.Model.ModelID = "" },
		func(c *config) { c.Model.TimeoutSeconds = 0 },
		func(c *config) { c.Model.MaxRetries = -1 },
		func(c *config) { c.Model.Concurrency = 0 },
		func(c *config) { c.Model.RequestDelayMin = -0.1 },
		func(c *config) { c.Model.RequestDelayMin = 0.5; c.Model.RequestDelayMax = 0.1 },
		func(c *config) { c.Model.RequestDelayMin = math.NaN() },
		func(c *config) { c.Model.RequestDelayMax = math.Inf(1) },
		func(c *config) { c.Model.ImageShortSide = 0 },
		func(c *config) { c.Model.ImageQuality = 101 },
		func(c *config) { c.Model.PromptMaxTagsPerType = -1 },
		func(c *config) { c.Model.HeadersJSON = "[]" },
		func(c *config) { c.Model.ExtraBodyJSON = "null" },
		func(c *config) { c.Model.Temperature = optionalFloat{value: 3, set: true} },
		func(c *config) { c.Model.MaxOutputTokens = optionalInt{value: 0, set: true} },
	}
	for index, mutate := range mutators {
		cfg := base()
		mutate(cfg)
		if err := cfg.validateModel(); err == nil {
			t.Errorf("第 %d 个非法配置应被拒绝", index)
		}
	}
	for _, storageType := range []string{"ftp", "s3"} {
		cfg := base()
		cfg.ShotsStorage = storageType
		if err := cfg.validateStorage(); err == nil {
			t.Errorf("存储类型 %q 的缺参配置应被拒绝", storageType)
		}
	}
	cfg := base()
	cfg.ShotsStorage = "file"
	if err := cfg.validateStorage(); err == nil || !strings.Contains(err.Error(), "local") {
		t.Fatalf("非法存储类型错误信息 = %v", err)
	}
}
