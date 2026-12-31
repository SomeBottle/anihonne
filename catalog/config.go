package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"math"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"anihonne/internal/storage"
)

const defaultDataDir = "./data"

// optionalFloat 区分“未配置”与显式配置为 0，供不带默认值的命令行参数使用
type optionalFloat struct {
	// value 是解析后的数值
	value float64
	// set 表示环境变量或命令行是否显式提供了值
	set bool
}

// String 返回适合放入命令行帮助文本的当前值
func (o *optionalFloat) String() string {
	if !o.set {
		return ""
	}
	return strconv.FormatFloat(o.value, 'g', -1, 64)
}

// Set 解析命令行或环境变量中的浮点数并标记为已配置
// raw 是待解析的十进制数字
func (o *optionalFloat) Set(raw string) error {
	value, err := strconv.ParseFloat(strings.TrimSpace(raw), 64)
	if err != nil || math.IsNaN(value) || math.IsInf(value, 0) {
		return fmt.Errorf("不是有限数字: %q", raw)
	}
	o.value = value
	o.set = true
	return nil
}

// optionalInt 区分“未配置”与显式配置为 0 的整数参数
type optionalInt struct {
	// value 是解析后的整数值
	value int
	// set 表示环境变量或命令行是否显式提供了值
	set bool
}

// String 返回适合放入命令行帮助文本的当前值
func (o *optionalInt) String() string {
	if !o.set {
		return ""
	}
	return strconv.Itoa(o.value)
}

// Set 解析命令行或环境变量中的十进制整数并标记为已配置
// raw 是待解析的整数字符串
func (o *optionalInt) Set(raw string) error {
	value, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil {
		return fmt.Errorf("不是整数: %q", raw)
	}
	o.value = value
	o.set = true
	return nil
}

// modelOptions 是图像标注模型的调用参数
type modelOptions struct {
	// BaseURL 是 OpenAI 兼容 API 的根地址
	BaseURL string
	// ModelID 是传给模型服务端的模型名称
	ModelID string
	// APIKey 是 Bearer 鉴权密钥，为空时不发送 Authorization
	APIKey string
	// HeadersJSON 是额外 HTTP 请求头的 JSON 对象文本
	HeadersJSON string
	// ExtraBodyJSON 是额外请求体的 JSON 对象文本
	ExtraBodyJSON string
	// Temperature 是可选采样温度
	Temperature optionalFloat
	// MaxOutputTokens 是可选的最大输出 token 数
	MaxOutputTokens optionalInt
	// TimeoutSeconds 是单次 HTTP 请求的超时秒数
	TimeoutSeconds int
	// MaxRetries 是失败后额外重试的最大次数
	MaxRetries int
	// Concurrency 是同时调用模型处理图像的最大数量
	Concurrency int
	// RequestDelayMin 是相邻模型请求之间随机等待时间的下限，单位为秒
	RequestDelayMin float64
	// RequestDelayMax 是相邻模型请求之间随机等待时间的上限，单位为秒，与下限同为 0 时不等待
	RequestDelayMax float64
	// ImageShortSide 是送入模型前把图像短边缩放到的像素上限
	ImageShortSide int
	// ImageQuality 是送入模型前重新编码 JPEG 的质量
	ImageQuality int
	// PromptMaxTagsPerType 是提示词中每类已有标签最多携带的数量
	PromptMaxTagsPerType int
}

// config 汇集 catalog 所有子命令共用的数据目录、存储和模型配置
type config struct {
	// DataDir 是 AniHonne 的数据根目录
	DataDir string
	// DBFile 是 SQLite 数据库文件路径，空值时使用 DataDir/db/anihonne.db
	DBFile string
	// ShotsStorage 是图像存储类型，只允许 local 或 s3
	ShotsStorage string
	// S3 是 s3 模式下的连接参数
	S3 storage.S3Config
	// Model 是图像标注服务参数
	Model modelOptions
}

// newConfigFromEnv 读取所有 ANIHONNE_* 环境变量并设置命令行参数的默认值
func newConfigFromEnv() (*config, error) {
	cfg := &config{
		DataDir:      envOrDefault("ANIHONNE_DATA_DIR", defaultDataDir),
		DBFile:       os.Getenv("ANIHONNE_DATA_DB_FILE"),
		ShotsStorage: envOrDefault("ANIHONNE_SHOTS_STORAGE", "local"),
		Model: modelOptions{
			BaseURL:              os.Getenv("ANIHONNE_MODEL_BASE_URL"),
			ModelID:              os.Getenv("ANIHONNE_MODEL_ID"),
			APIKey:               os.Getenv("ANIHONNE_MODEL_API_KEY"),
			HeadersJSON:          envOrDefault("ANIHONNE_MODEL_HEADERS", "{}"),
			ExtraBodyJSON:        envOrDefault("ANIHONNE_MODEL_EXTRA_BODY", "{}"),
			TimeoutSeconds:       120,
			MaxRetries:           3,
			Concurrency:          2,
			RequestDelayMin:      1,
			RequestDelayMax:      3,
			ImageShortSide:       480,
			ImageQuality:         85,
			PromptMaxTagsPerType: 120,
		},
		S3: storage.S3Config{
			Endpoint:     os.Getenv("ANIHONNE_SHOTS_STORAGE_S3_ENDPOINT"),
			Region:       os.Getenv("ANIHONNE_SHOTS_STORAGE_S3_REGION"),
			Bucket:       os.Getenv("ANIHONNE_SHOTS_STORAGE_S3_BUCKET"),
			AccessKey:    os.Getenv("ANIHONNE_SHOTS_STORAGE_S3_ACCESS_KEY"),
			SecretKey:    os.Getenv("ANIHONNE_SHOTS_STORAGE_S3_SECRET_KEY"),
			SessionToken: os.Getenv("ANIHONNE_SHOTS_STORAGE_S3_SESSION_TOKEN"),
		},
	}
	var err error
	if value := os.Getenv("ANIHONNE_SHOTS_STORAGE_S3_PATH_STYLE_ACCESS"); value != "" {
		cfg.S3.PathStyleAccess, err = strconv.ParseBool(value)
		if err != nil {
			return nil, fmt.Errorf("解析 ANIHONNE_SHOTS_STORAGE_S3_PATH_STYLE_ACCESS: %w", err)
		}
	}
	envInts := []struct {
		name   string
		target *int
	}{
		{"ANIHONNE_MODEL_TIMEOUT", &cfg.Model.TimeoutSeconds},
		{"ANIHONNE_MODEL_MAX_RETRIES", &cfg.Model.MaxRetries},
		{"ANIHONNE_MODEL_CONCURRENCY", &cfg.Model.Concurrency},
		{"ANIHONNE_MODEL_IMAGE_SHORT_SIDE_PX", &cfg.Model.ImageShortSide},
		{"ANIHONNE_MODEL_IMAGE_QUALITY", &cfg.Model.ImageQuality},
		{"ANIHONNE_MODEL_PROMPT_MAX_TAGS_PER_TYPE", &cfg.Model.PromptMaxTagsPerType},
	}
	for _, item := range envInts {
		if value := os.Getenv(item.name); value != "" {
			*item.target, err = strconv.Atoi(strings.TrimSpace(value))
			if err != nil {
				return nil, fmt.Errorf("解析 %s: %w", item.name, err)
			}
		}
	}
	envFloats := []struct {
		name   string
		target *float64
	}{
		{"ANIHONNE_MODEL_REQUEST_DELAY_MIN", &cfg.Model.RequestDelayMin},
		{"ANIHONNE_MODEL_REQUEST_DELAY_MAX", &cfg.Model.RequestDelayMax},
	}
	for _, item := range envFloats {
		if value := os.Getenv(item.name); value != "" {
			*item.target, err = strconv.ParseFloat(strings.TrimSpace(value), 64)
			if err != nil {
				return nil, fmt.Errorf("解析 %s: %w", item.name, err)
			}
		}
	}
	if value := os.Getenv("ANIHONNE_MODEL_TEMPERATURE"); value != "" {
		if err := cfg.Model.Temperature.Set(value); err != nil {
			return nil, fmt.Errorf("解析 ANIHONNE_MODEL_TEMPERATURE: %w", err)
		}
	}
	if value := os.Getenv("ANIHONNE_MODEL_MAX_OUTPUT_TOKENS"); value != "" {
		if err := cfg.Model.MaxOutputTokens.Set(value); err != nil {
			return nil, fmt.Errorf("解析 ANIHONNE_MODEL_MAX_OUTPUT_TOKENS: %w", err)
		}
	}
	return cfg, nil
}

// envOrDefault 读取环境变量，未设置时返回 fallback
// name 是环境变量名
// fallback 是环境变量为空时使用的默认值
func envOrDefault(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

// registerConfigFlags 把 cfg 的字段注册成命令行参数，命令行值优先于环境变量
// fs 是当前子命令的参数集合
// cfg 保存已经由环境变量填充的默认值
func registerConfigFlags(fs *flag.FlagSet, cfg *config) {
	fs.StringVar(&cfg.DataDir, "data-dir", cfg.DataDir, "数据目录（环境变量 ANIHONNE_DATA_DIR）")
	fs.StringVar(&cfg.DBFile, "data-db-file", cfg.DBFile, "SQLite 数据库文件（环境变量 ANIHONNE_DATA_DB_FILE）")
	fs.StringVar(&cfg.ShotsStorage, "shots-storage", cfg.ShotsStorage, "图像存储类型：local 或 s3（环境变量 ANIHONNE_SHOTS_STORAGE）")
	fs.StringVar(&cfg.S3.Endpoint, "shots-storage-s3-endpoint", cfg.S3.Endpoint, "S3 Endpoint（环境变量 ANIHONNE_SHOTS_STORAGE_S3_ENDPOINT）")
	fs.StringVar(&cfg.S3.Region, "shots-storage-s3-region", cfg.S3.Region, "S3 Region（环境变量 ANIHONNE_SHOTS_STORAGE_S3_REGION）")
	fs.StringVar(&cfg.S3.Bucket, "shots-storage-s3-bucket", cfg.S3.Bucket, "S3 Bucket（环境变量 ANIHONNE_SHOTS_STORAGE_S3_BUCKET）")
	fs.StringVar(&cfg.S3.AccessKey, "shots-storage-s3-access-key", cfg.S3.AccessKey, "S3 Access Key（环境变量 ANIHONNE_SHOTS_STORAGE_S3_ACCESS_KEY）")
	fs.StringVar(&cfg.S3.SecretKey, "shots-storage-s3-secret-key", cfg.S3.SecretKey, "S3 Secret Key（环境变量 ANIHONNE_SHOTS_STORAGE_S3_SECRET_KEY）")
	fs.StringVar(&cfg.S3.SessionToken, "shots-storage-s3-session-token", cfg.S3.SessionToken, "S3 Session Token（环境变量 ANIHONNE_SHOTS_STORAGE_S3_SESSION_TOKEN）")
	fs.BoolVar(&cfg.S3.PathStyleAccess, "shots-storage-s3-path-style-access", cfg.S3.PathStyleAccess, "S3 是否使用路径风格访问（环境变量 ANIHONNE_SHOTS_STORAGE_S3_PATH_STYLE_ACCESS）")

	fs.StringVar(&cfg.Model.BaseURL, "model-base-url", cfg.Model.BaseURL, "多模态模型 API Base URL（环境变量 ANIHONNE_MODEL_BASE_URL）")
	fs.StringVar(&cfg.Model.ModelID, "model-id", cfg.Model.ModelID, "多模态模型 ID（环境变量 ANIHONNE_MODEL_ID）")
	fs.StringVar(&cfg.Model.APIKey, "model-api-key", cfg.Model.APIKey, "多模态模型 API Key（环境变量 ANIHONNE_MODEL_API_KEY）")
	fs.StringVar(&cfg.Model.HeadersJSON, "model-headers", cfg.Model.HeadersJSON, "附加 HTTP 请求头 JSON 对象（环境变量 ANIHONNE_MODEL_HEADERS）")
	fs.StringVar(&cfg.Model.ExtraBodyJSON, "model-extra-body", cfg.Model.ExtraBodyJSON, "附加请求体 JSON 对象（环境变量 ANIHONNE_MODEL_EXTRA_BODY）")
	fs.Var(&cfg.Model.Temperature, "model-temperature", "模型采样温度，留空则不发送（环境变量 ANIHONNE_MODEL_TEMPERATURE）")
	fs.Var(&cfg.Model.MaxOutputTokens, "model-max-output-tokens", "最大输出 token 数，留空则不发送（环境变量 ANIHONNE_MODEL_MAX_OUTPUT_TOKENS）")
	fs.IntVar(&cfg.Model.TimeoutSeconds, "model-timeout", cfg.Model.TimeoutSeconds, "单次模型请求超时秒数（环境变量 ANIHONNE_MODEL_TIMEOUT）")
	fs.IntVar(&cfg.Model.MaxRetries, "model-max-retries", cfg.Model.MaxRetries, "模型请求失败后的最大重试次数（环境变量 ANIHONNE_MODEL_MAX_RETRIES）")
	fs.IntVar(&cfg.Model.Concurrency, "model-concurrency", cfg.Model.Concurrency, "同时处理图像的并发数（环境变量 ANIHONNE_MODEL_CONCURRENCY）")
	fs.Float64Var(&cfg.Model.RequestDelayMin, "model-request-delay-min", cfg.Model.RequestDelayMin, "模型请求之间随机等待时间的下限，单位为秒（环境变量 ANIHONNE_MODEL_REQUEST_DELAY_MIN）")
	fs.Float64Var(&cfg.Model.RequestDelayMax, "model-request-delay-max", cfg.Model.RequestDelayMax, "模型请求之间随机等待时间的上限，单位为秒（环境变量 ANIHONNE_MODEL_REQUEST_DELAY_MAX）")
	fs.IntVar(&cfg.Model.ImageShortSide, "model-image-short-side-px", cfg.Model.ImageShortSide, "送入模型前图像短边的像素上限（环境变量 ANIHONNE_MODEL_IMAGE_SHORT_SIDE_PX）")
	fs.IntVar(&cfg.Model.ImageQuality, "model-image-quality", cfg.Model.ImageQuality, "送入模型前 JPEG 压缩质量（环境变量 ANIHONNE_MODEL_IMAGE_QUALITY）")
	fs.IntVar(&cfg.Model.PromptMaxTagsPerType, "model-prompt-max-tags-per-type", cfg.Model.PromptMaxTagsPerType, "提示词每类最多携带的已有标签数（环境变量 ANIHONNE_MODEL_PROMPT_MAX_TAGS_PER_TYPE）")
}

// normalizePaths 在参数解析后计算默认数据库路径并把路径转为绝对路径
func (c *config) normalizePaths() error {
	if strings.TrimSpace(c.DataDir) == "" {
		return errors.New("data-dir 不能为空")
	}
	absDir, err := filepath.Abs(c.DataDir)
	if err != nil {
		return fmt.Errorf("解析 data-dir: %w", err)
	}
	c.DataDir = absDir
	if strings.TrimSpace(c.DBFile) == "" {
		c.DBFile = filepath.Join(c.DataDir, "db", "anihonne.db")
		return nil
	}
	absDB, err := filepath.Abs(c.DBFile)
	if err != nil {
		return fmt.Errorf("解析 data-db-file: %w", err)
	}
	c.DBFile = absDB
	return nil
}

// storageConfig 根据当前配置构造 internal/storage 所需的参数
func (c *config) storageConfig() storage.Config {
	return storage.Config{
		Type:      strings.ToLower(strings.TrimSpace(c.ShotsStorage)),
		LocalRoot: c.DataDir,
		S3:        c.S3,
	}
}

// validateStorage 校验存储类型以及启用 S3 时必填的连接参数
func (c *config) validateStorage() error {
	switch strings.ToLower(strings.TrimSpace(c.ShotsStorage)) {
	case "local":
		return nil
	case "s3":
		if strings.TrimSpace(c.S3.Endpoint) == "" || strings.TrimSpace(c.S3.Bucket) == "" ||
			c.S3.AccessKey == "" || c.S3.SecretKey == "" {
			return errors.New("启用 S3 存储时必须提供 endpoint、bucket、access key 和 secret key")
		}
		return nil
	default:
		return fmt.Errorf("shots-storage 只允许 local 或 s3，得到 %q", c.ShotsStorage)
	}
}

// validateModel 校验同步和导入会用到的模型调用配置
func (c *config) validateModel() error {
	if strings.TrimSpace(c.Model.BaseURL) == "" {
		return errors.New("model-base-url 不能为空")
	}
	parsed, err := url.Parse(strings.TrimSpace(c.Model.BaseURL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New("model-base-url 必须是包含 http 或 https 协议的完整 URL")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("model-base-url 不能包含查询参数或片段")
	}
	if strings.TrimSpace(c.Model.ModelID) == "" {
		return errors.New("model-id 不能为空")
	}
	if c.Model.TimeoutSeconds <= 0 {
		return errors.New("model-timeout 必须大于 0")
	}
	if c.Model.MaxRetries < 0 {
		return errors.New("model-max-retries 不能小于 0")
	}
	if c.Model.Concurrency < 1 {
		return errors.New("model-concurrency 必须大于 0")
	}
	if math.IsNaN(c.Model.RequestDelayMin) || math.IsNaN(c.Model.RequestDelayMax) ||
		math.IsInf(c.Model.RequestDelayMin, 0) || math.IsInf(c.Model.RequestDelayMax, 0) ||
		c.Model.RequestDelayMin < 0 || c.Model.RequestDelayMax < 0 ||
		c.Model.RequestDelayMin > c.Model.RequestDelayMax {
		return errors.New("model-request-delay-min 和 model-request-delay-max 必须满足 0 <= min <= max")
	}
	if c.Model.ImageShortSide < 1 {
		return errors.New("model-image-short-side-px 必须大于 0")
	}
	if c.Model.ImageQuality < 1 || c.Model.ImageQuality > 100 {
		return errors.New("model-image-quality 必须在 1 到 100 之间")
	}
	if c.Model.PromptMaxTagsPerType < 0 {
		return errors.New("model-prompt-max-tags-per-type 不能小于 0")
	}
	if c.Model.Temperature.set && (c.Model.Temperature.value < 0 || c.Model.Temperature.value > 2) {
		return errors.New("model-temperature 必须在 0 到 2 之间")
	}
	if c.Model.MaxOutputTokens.set && c.Model.MaxOutputTokens.value <= 0 {
		return errors.New("model-max-output-tokens 必须大于 0")
	}
	if _, err := parseHeaders(c.Model.HeadersJSON); err != nil {
		return err
	}
	if _, err := parseExtraBody(c.Model.ExtraBodyJSON); err != nil {
		return err
	}
	return nil
}

// modelTimeout 返回单次模型 HTTP 请求的超时时间
func (c *config) modelTimeout() time.Duration {
	return time.Duration(c.Model.TimeoutSeconds) * time.Second
}

// parseHeaders 解析额外请求头 JSON，要求所有值都是字符串
// raw 是 JSON 对象文本，空字符串等价于空对象
func parseHeaders(raw string) (map[string]string, error) {
	headers := map[string]string{}
	if strings.TrimSpace(raw) == "" {
		return headers, nil
	}
	var values map[string]any
	if err := json.Unmarshal([]byte(raw), &values); err != nil {
		return nil, fmt.Errorf("model-headers 必须是 JSON 对象: %w", err)
	}
	if values == nil {
		return nil, errors.New("model-headers 必须是 JSON 对象")
	}
	for key, value := range values {
		text, ok := value.(string)
		if !ok {
			return nil, fmt.Errorf("model-headers 中 %q 的值必须是字符串", key)
		}
		if strings.TrimSpace(key) == "" {
			return nil, errors.New("model-headers 不允许空名称")
		}
		headers[key] = text
	}
	return headers, nil
}

// parseExtraBody 解析附加请求体 JSON，要求顶层是对象
// raw 是 JSON 对象文本，空字符串等价于空对象
func parseExtraBody(raw string) (map[string]any, error) {
	if strings.TrimSpace(raw) == "" {
		return map[string]any{}, nil
	}
	decoder := json.NewDecoder(strings.NewReader(raw))
	decoder.UseNumber()
	var body map[string]any
	if err := decoder.Decode(&body); err != nil {
		return nil, fmt.Errorf("model-extra-body 必须是 JSON 对象: %w", err)
	}
	if body == nil {
		return nil, errors.New("model-extra-body 必须是 JSON 对象")
	}
	var trailing any
	if err := decoder.Decode(&trailing); err != io.EOF {
		return nil, errors.New("model-extra-body 只能包含一个 JSON 对象")
	}
	return body, nil
}

// syncOptions 是 catalog sync 独有的抓取参数
type syncOptions struct {
	// URL 是 animeshot 站点根地址，末尾是否有斜杠均可
	URL string
	// StartPage 是开始抓取的列表页页码
	StartPage int
	// MaxPages 是最多扫描的页数，0 表示不额外限制
	MaxPages int
	// DelayMin 是两次站点请求之间的最小延迟秒数
	DelayMin float64
	// DelayMax 是两次站点请求之间的最大延迟秒数
	DelayMax float64
	// Full 为 true 时忽略已入库边界，完整重扫所有指定页面
	Full bool
}

// defaultSyncOptions 返回参考下载脚本对应的抓取默认值
func defaultSyncOptions() syncOptions {
	return syncOptions{URL: "https://as2.bitinn.net", StartPage: 1, DelayMin: 1, DelayMax: 2}
}

// registerSyncFlags 注册 catalog sync 独有的命令行参数
// fs 是 sync 子命令的参数集合
// options 保存解析结果
func registerSyncFlags(fs *flag.FlagSet, options *syncOptions) {
	fs.StringVar(&options.URL, "url", options.URL, "animeshot 站点根 URL，末尾斜杠可有可无")
	fs.IntVar(&options.StartPage, "start-page", options.StartPage, "开始抓取的列表页页码")
	fs.IntVar(&options.MaxPages, "max-pages", options.MaxPages, "最多扫描的页数，0 表示不额外限制")
	fs.Float64Var(&options.DelayMin, "delay-min", options.DelayMin, "两次站点请求之间的最小延迟秒数")
	fs.Float64Var(&options.DelayMax, "delay-max", options.DelayMax, "两次站点请求之间的最大延迟秒数")
	fs.BoolVar(&options.Full, "full", options.Full, "完整重扫指定页面，而不是遇到已有条目就停止")
}

// validate 校验抓取参数，并把 URL 规范化为没有尾部斜杠的形式
func (o *syncOptions) validate() error {
	parsed, err := url.Parse(strings.TrimSpace(o.URL))
	if err != nil || parsed.Host == "" || (parsed.Scheme != "http" && parsed.Scheme != "https") {
		return errors.New("url 必须是包含 http 或 https 协议的完整 URL")
	}
	if parsed.RawQuery != "" || parsed.Fragment != "" {
		return errors.New("url 不能包含查询参数或片段")
	}
	if parsed.Path != "" && parsed.Path != "/" {
		return errors.New("url 必须指向站点根目录")
	}
	o.URL = strings.TrimRight(parsed.String(), "/")
	if o.StartPage < 1 {
		return errors.New("start-page 必须大于 0")
	}
	if o.MaxPages < 0 {
		return errors.New("max-pages 不能小于 0")
	}
	if o.DelayMin < 0 || o.DelayMax < 0 || math.IsNaN(o.DelayMin) || math.IsNaN(o.DelayMax) ||
		math.IsInf(o.DelayMin, 0) || math.IsInf(o.DelayMax, 0) || o.DelayMin > o.DelayMax {
		return errors.New("delay-min 和 delay-max 必须满足 0 <= delay-min <= delay-max")
	}
	return nil
}
