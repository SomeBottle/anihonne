# anihonne
Let anime speak your mind. Inspired by bitinn/animeshot2.

## 构建

项目使用了 `mattn/go-sqlite3`，并依赖于其 FTS5 扩展，因此构建、测试和运行都必须带 `-tags sqlite_fts5`。

> 同时需要启用 CGO，并安装可用的 C 编译器。

```bash
go build -tags sqlite_fts5 ./catalog
go build -tags sqlite_fts5 ./search
go test -tags sqlite_fts5 ./...
# 运行服务时同样需要该标签
go run -tags sqlite_fts5 ./search
```

## 环境变量

下方列出程序实际读取的环境变量。

* catalog 和 search 各自使用的配置项中，除 `ANIHONNE_SIMPLE_EXTENSION` 外都有对应的命令行参数，可以覆盖环境变量（例如 `ANIHONNE_DATA_DIR` 对应 `--data-dir`）。

### 数据目录与扩展

catalog 与 search 共用以下环境变量:  

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ANIHONNE_DATA_DIR` | `./data` | 数据目录。保存数据库目录、本地图像以及 legacy 元数据 |
| `ANIHONNE_DATA_DB_FILE` | `$ANIHONNE_DATA_DIR/db/anihonne.db` | SQLite 数据库文件路径 |
| `ANIHONNE_SIMPLE_EXTENSION` | 使用内嵌扩展 | 自定义 simple 动态库路径。程序内嵌 Windows/Linux amd64 版本，其他平台需要指定 |

### catalog

#### 图像存储

`ANIHONNE_SHOTS_STORAGE` 选择图像存储方式，仅当其为 `s3` 时使用下面的 S3 变量。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ANIHONNE_SHOTS_STORAGE` | `local` | 图像存储方式：`local` 或 `s3` |
| `ANIHONNE_SHOTS_STORAGE_S3_ENDPOINT` | 未设置（采用 S3 时必填） | S3 兼容服务地址，必须是完整的 `http://` 或 `https://` URL |
| `ANIHONNE_SHOTS_STORAGE_S3_REGION` | 未设置 | S3 Region |
| `ANIHONNE_SHOTS_STORAGE_S3_BUCKET` | 未设置（采用 S3 时必填） | 保存图像的存储桶名称 |
| `ANIHONNE_SHOTS_STORAGE_S3_ACCESS_KEY` | 未设置（采用 S3 时必填） | S3 Access Key |
| `ANIHONNE_SHOTS_STORAGE_S3_SECRET_KEY` | 未设置（采用 S3 时必填） | S3 Secret Key |
| `ANIHONNE_SHOTS_STORAGE_S3_SESSION_TOKEN` | 未设置 | 临时会话令牌 |
| `ANIHONNE_SHOTS_STORAGE_S3_PATH_STYLE_ACCESS` | `false` | 是否使用路径风格访问存储桶 |

#### 多模态模型

用于 `catalog sync` 与 `catalog import-legacy`。

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ANIHONNE_MODEL_BASE_URL` | 未设置（必填） | OpenAI 风格 API 的 Base URL，程序默认在末尾拼接 `/chat/completions`，已以该路径结尾时则会直接使用 |
| `ANIHONNE_MODEL_ID` | 未设置（必填） | 模型名称 |
| `ANIHONNE_MODEL_API_KEY` | 未设置 | Bearer API Key。为空时不会发送 `Authorization` 请求头 |
| `ANIHONNE_MODEL_HEADERS` | `{}` | 附加 HTTP 请求头，JSON Object，值必须为字符串 |
| `ANIHONNE_MODEL_EXTRA_BODY` | `{}` | 附加到请求体的字段，JSON Object |
| `ANIHONNE_MODEL_TEMPERATURE` | 未设置 | 采样温度。设置时范围为 `0` 到 `2`，未设置则不发送 |
| `ANIHONNE_MODEL_MAX_OUTPUT_TOKENS` | 未设置 | 最大输出 token 数，对应请求体的 `max_tokens`，未设置则不会发送 |
| `ANIHONNE_MODEL_TIMEOUT` | `120` | 单次模型 HTTP 请求超时时间，单位为秒 |
| `ANIHONNE_MODEL_MAX_RETRIES` | `3` | 请求失败后的最大重试次数 |
| `ANIHONNE_MODEL_CONCURRENCY` | `2` | 同时调用模型处理图像的最大并发数 |
| `ANIHONNE_MODEL_REQUEST_DELAY_MIN` | `1` | 相邻模型请求之间随机等待时间的下限，单位为秒 |
| `ANIHONNE_MODEL_REQUEST_DELAY_MAX` | `3` | 相邻模型请求之间随机等待时间的上限，单位为秒，最大和最小值都为 `0` 时不等待 |
| `ANIHONNE_MODEL_IMAGE_SHORT_SIDE_PX` | `480` | 送入模型前图像短边的像素上限，不会放大小图 |
| `ANIHONNE_MODEL_IMAGE_QUALITY` | `85` | 送入模型前 JPEG 压缩质量，范围为 `1` 到 `100` |
| `ANIHONNE_MODEL_PROMPT_MAX_TAGS_PER_TYPE` | `120` | 提示词中每种类型最多携带的已有标签数（emotions、actions、tones） |

模型配置示例:  

```bash
export ANIHONNE_MODEL_BASE_URL=https://api.example.com/v1
export ANIHONNE_MODEL_ID=your-vision-model
export ANIHONNE_MODEL_API_KEY=your-api-key

# 可选：附加模型服务支持的请求参数，字段名以服务文档为准
export ANIHONNE_MODEL_EXTRA_BODY='{"reasoning_effort":"high"}'
```

### search

| 环境变量 | 默认值 | 说明 |
| --- | --- | --- |
| `ANIHONNE_SEARCH_LISTEN` | `:8080` | HTTP 监听地址 |
| `ANIHONNE_SEARCH_QUERY_PAGINATION_LIMIT` | `10` | `POST /v1/query` 每页返回的截图数量 |
| `ANIHONNE_SEARCH_TAGS_PAGINATION_LIMIT` | `100` | `GET /v1/tags` 每页返回的标签数量 |
| `ANIHONNE_SEARCH_IMAGE_BASE_URL` | 未设置 | 对外可访问的图像 URL BaseURL。设置后使用 `BaseURL + / + image_path`，为空时会直接使用数据库中的 `image_url` |
| `ANIHONNE_SEARCH_QUERY_WINDOW_SIZE` | `60` | 请求限频滑动窗口长度，单位为秒 |
| `ANIHONNE_SEARCH_QUERY_RATE_LIMIT` | `60` | 每个 IP 在窗口内允许的最大请求数。`/v1/query` 与 `/v1/tags` 共享这个窗口 |

search 同样使用 `ANIHONNE_DATA_DIR` 和 `ANIHONNE_DATA_DB_FILE` 定位数据库。
