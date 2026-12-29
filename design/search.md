# AniHonne search 部分设计

相关环境变量:  

```bash
# 搜索时每页返回的结果数量
ANIHONNE_SEARCH_QUERY_PAGINATION_LIMIT=10
# 查询标签时每页返回的结果数量
ANIHONNE_SEARCH_TAGS_PAGINATION_LIMIT=100
# 可访问的图像 URL BaseURL
ANIHONNE_SEARCH_IMAGE_BASE_URL=
```

## 1. 接口

### 1.1. POST /v1/query

给用户提供查询服务的接口。  

接受 JSON 格式表单:  

```json
{
    "q": "<查询内容>",
    "filters": {
        "tags": [1, 2]
    },
    "page": 2
}
```

* `q` 可为空，为空的时候直接按 `filters` 筛选，如果没有 `filters` 就按创建时间倒序返回最新截图
* `filters` 为可选字段。目前支持:  
    * `tags`: 标签列表，每一项是唯一的标签 ID。查询结果按标签取交集。
* `page` 为可选字段，当前页码。如果不填默认 1

查询成功响应:  

```json
{
    "msg": "<响应消息>",
    "data": {
        "items": [
            {
                "image_id": "xxxx",
                "source_url": "https://as2.bitinn.net/shot/<image_id>",
                "image_url": "xxxx",
                "subtitle": "xxxxx",
                "tags": [
                    {
                        "id": 1,
                        "type": "emotions",
                        "label": "疲惫",
                        "usage_count": 4
                    },
                    {
                        "id": 2,
                        "type": "emotions",
                        "label": "无奈",
                        "usage_count": 2
                    }
                ],
                "created_at": 1798329600
            }
        ],
        "pagination": {
            "page": 2,
            "has_more": false
        }
    }
}
```

* `source_url` 目前为 animeshot 详情页 URL，可以通过拼接 `image_id` 得到
* `image_url` 这里，如果没有配置 `ANIHONNE_SEARCH_IMAGE_BASE_URL`，那么就返回数据库中的 `image_url`；否则和数据库中的 `image_path` 拼接得到可访问地址

> 响应状态码依托 HTTP 状态码即可，不需要专门设计 code 这种字段。  

### 1.2. GET /v1/tags

给用户提供现有标签查询的接口。  

**查询参数**:  

| 参数 | 描述 | 类型 | 是否必须 |
| --- | --- | --- | --- |
| `t` | 标签类型 | 字符串，**支持多个**，如 `/v1/tags?t=emotions&t=actions` | 是 |
| `q` | 标签搜索关键词（包含匹配） | 字符串 | 否 |
| `page` | 当前页码 | 整数 | 否 |

* `q` 为空时按使用频率降序排列
* `q` 非空时先按匹配程度排序（比如前缀匹配的优先排在前面），再按使用频率降序排列

**返回内容**：  

```json
{
    "msg": "OK",
    "data": {
        "items": [
            {
                "id": 1,
                "type": "emotions",
                "label": "开心",
                "usage_count": 128
            },
            {
                "id": 12,
                "type": "actions",
                "label": "微笑",
                "usage_count": 96
            }
        ],
        "pagination": {
            "page": 1,
            "has_more": false
        }
    }
}
```

### 1.3. 失败响应

以特定的 HTTP 状态码响应（比如访问过快时返回 429），`data` 为空:  

```json
{
    "msg": "错误信息",  
    "data": {}
}
```

## 2. 限制

### 2.1. query 接口

* `q` 最多只能有 50 个 Unicode 码点
* `filter.tags` 最多 10 个标签 ID
* `page` 为 >=1 的正整数

同时需要自动对传入的标签 ID 去重，同时限制最大分页数（防止有超大 OFFSET 出现）。

(同时要防止注入攻击)

### 2.2. tags 接口

* `t` 只允许定义好的标签类型 `type`，详见 catalog 那边在数据库的设计，程序可以校验是否是合法的标签类型（不合法可以返回 HTTP 400）。  
* `q` 和标签长度有一样的限制。
* `page` 也要限制最大分页数

### 2.3. 接口限频

采用滑动窗口策略对接口进行限频，以上查询接口**共享一个窗口**，具体由环境变量配置:  

```bash
# 按秒计算的窗口大小
ANIHONNE_SEARCH_QUERY_WINDOW_SIZE=60
# 窗口内最大请求数
ANIHONNE_SEARCH_QUERY_RATE_LIMIT=60
```

标识用户采用 IP 地址哈希（不存储完整 IP）。

## 3. 关于数据库

### 3.1. 初始化

1. 因为 search 和 catalog 服务可能要同时访问 SQLite 数据，**建议启用 WAL 模式**。
2. 每个用于查询的 SQLite 连接都需要注册或加载 `simple` 扩展，并使用与 catalog 一致的 `tokenizer` 配置，初始化连接时可以配置:  

    ```sql
    PRAGMA busy_timeout = 5000;
    PRAGMA query_only = ON;
    ```

    查询截图和获取关联标签的两个操作可以放在同一个短暂的读事务中，**确保 catalog 同时写入数据库时，两次查询看到的是同一份数据快照**。  

### 3.2. 动态 SQL 和注入防护

根据标签数量、标签类型数量动态生成 IN 的参数占位符即可，所有用户输入都通过参数绑定传入，不要直接拼接成 SQL。同时将参数绑定与 FTS5 查询语法处理区分开，全文检索的输入还应经过 `simple_query()` or `jieba_query()` 转换，并妥善处理空查询表达式及语法错误。  

## 4. 接口查询实现

### 4.1. 公共处理逻辑

* 查询前应该进行**与 catalog 一致的字符串规范化**处理。
* 两个接口均使用 `LIMIT` + `OFFSET` 实现分页，由于响应中需要提供 `has_more`，因此每次多查询一条记录（不需要 `COUNT(*)`）。
* **尽量用到 catalog 中现有设计的数据库索引**。
* 整体查询实现上应当**充分考虑性能影响**。

### 4.2. POST /v1/query

#### 4.2.1. 标签筛选

在 `filters` 中指定了多个标签时，查询结果应当对标签取交集。

#### 4.2.2. q 为空时的查询

`q` 为空时就不需要倒排索引了，直接绕过 FTS5，从原始数据表 `anihonne_shots` 中查询即可。  

#### 4.2.3. q 非空时的查询

这里就需要利用 `simple` 扩展提供的 `simple_query()` or `jieba_query()` 函数来生成 FTS5 查询表达式了。

查询时同时利用**主索引表**与**补充的拼音索引表**，采用**分级排序**：  

1. 主索引表命中的结果优先展示；
2. 补充的拼音索引表中命中的结果作为补充；
3. 同一级别的结果按照 BM25 相关度排序；
4. 相关度相同时按创建时间以及 ID 倒序排列。

示例查询语句（不一定要按照这个实现）：  

```sql
WITH main_hits AS MATERIALIZED (
    SELECT
        rowid AS shot_id,
        0 AS priority,
        bm25(
            anihonne_shots_fts,
            5.0, 2.0, 2.0, 2.0,
            1.0, 1.5, 2.0, 2.0
        ) AS score -- 指定 subtitle, emotions, actions, tones 等字段的权重
    FROM anihonne_shots_fts
    WHERE anihonne_shots_fts MATCH :match
),
hits AS (
    SELECT shot_id, priority, score
    FROM main_hits

    UNION ALL

    SELECT
        rowid AS shot_id,
        1 AS priority,
        bm25(anihonne_shots_pinyin_fts) AS score
    FROM anihonne_shots_pinyin_fts
    WHERE anihonne_shots_pinyin_fts MATCH :match
        AND rowid NOT IN (
            SELECT shot_id FROM main_hits
        )
)
SELECT
    s.id,
    s.image_id,
    s.image_path,
    s.image_url,
    s.subtitle,
    s.created_at
FROM hits AS h
JOIN anihonne_shots AS s ON s.id = h.shot_id
WHERE 1 = 1
    -- 如有需要，在这里加入标签筛选条件
ORDER BY
    h.priority ASC,
    h.score ASC,
    s.created_at DESC,
    s.id DESC
LIMIT :fetch_limit OFFSET :offset;
```

初步的权重设计:  

| 字段 | 权重 |
| --- | --- |
| `subtitle` | 5.0 |
| `emotions` | 2.0 |
| `actions` | 2.0 |
| `tones` | 2.0 |
| `objects` | 1.0 |
| `meaning` | 1.5 |
| `intents` | 2.0 |
| `search_queries` | 2.0 |

#### 4.2.4. 获取截图关联的标签

示例 SQL (不一定按照这个实现):  

```sql
SELECT
    r.shot_id,
    t.id,
    t.type,
    t.label,
    t.usage_count
FROM anihonne_shots_tags_rel AS r
JOIN anihonne_tags AS t
    ON t.id = r.tag_id
WHERE r.shot_id IN (:shot1, :shot2, :shot3)
ORDER BY
    r.shot_id ASC,
    t.type ASC,
    t.usage_count DESC,
    t.label ASC;
```

**不要对每张截图单独执行一次标签查询**，这样可以避免 N+1 查询问题。同时也不要在分页之前直接 JOIN 标签表，否则一张截图关联多个标签会影响分页。

### 4.3. GET /v1/tags

此接口不用经过 FTS5。  

#### 4.3.1. q 为空时的查询

示例 SQL:  

```sql
SELECT id, type, label, usage_count
FROM anihonne_tags
WHERE type IN (:type1, :type2)
    AND usage_count > 0
ORDER BY
    usage_count DESC,
    type ASC,
    label ASC
LIMIT :fetch_limit OFFSET :offset;
```

#### 4.3.2. q 非空时的查询

可使用 SQLite 内置的 `instr()` 函数进行包含匹配，匹配程度从高到低依次为：

1. 完全匹配
2. 前缀匹配
3. 包含匹配

同等匹配程度下按照标签使用频率降序排列。  

```sql
SELECT id, type, label, usage_count
FROM anihonne_tags
WHERE type IN (:type1, :type2)
    AND usage_count > 0
    AND instr(label, :q) > 0
ORDER BY
    CASE
        WHEN label = :q THEN 0
        WHEN instr(label, :q) = 1 THEN 1
        ELSE 2
    END,
    usage_count DESC,
    type ASC,
    label ASC
LIMIT :fetch_limit OFFSET :offset;
```