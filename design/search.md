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
    "cursor": null
}
```

* `q` 可为空，为空的时候直接按 `filters` 筛选，如果没有 `filters` 就按创建时间倒序返回最新截图
* `filters` 为可选字段。目前支持:  
    * `tags`: 标签列表，每一项是唯一的标签 ID。查询结果按标签取交集。
* `cursor` 为可选字段，当前游标。如果不填默认 `null`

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
            "cursor": "<opaque_cursor>",
            "has_more": false
        }
    }
}
```

* `source_url` 目前为 animeshot 详情页 URL，可以通过拼接 `image_id` 得到
* `image_url` 这里，如果没有配置 `ANIHONNE_SEARCH_IMAGE_BASE_URL`，那么就返回数据库中的 `image_url`；否则和数据库中的 `image_path` 拼接得到可访问地址

* `cursor` 可以由排序字段**稳定序列化后再编码**（如 Base64）得到。

> 响应状态码依托 HTTP 状态码即可，不需要专门设计 code 这种字段。  

### 1.2. GET /v1/tags

给用户提供现有标签查询的接口。  

**查询参数**:  

| 参数 | 描述 | 类型 | 是否必须 |
| --- | --- | --- | --- |
| `t` | 标签类型 | 字符串，**支持多个**，如 `/v1/tags?t=emotions&t=actions` | 是 |
| `q` | 标签搜索关键词（包含匹配） | 字符串 | 否 |
| `cursor` | 当前游标 | 字符串 | 否 |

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
            "cursor": "<opaque_cursor>",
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

同时需要自动对传入的标签 ID 去重。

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
* 两个接口均使用**游标**实现分页，由于响应中需要提供 `has_more`，因此每次多查询一条记录（不需要 `COUNT(*)`）。
* **尽量用到 catalog 中现有设计的数据库索引**。
* 整体查询实现上应当**充分考虑性能影响**。

### 4.2. POST /v1/query

#### 4.2.1. 标签筛选

在 `filters` 中指定了多个标签时，查询结果应当对标签取交集。

#### 4.2.2. q 为空时的查询

`q` 为空时就不需要倒排索引了，直接绕过 FTS5，从原始数据表 `anihonne_shots` 中查询即可。  

#### 4.2.3. q 非空时的查询

这里就需要利用 `simple` 扩展提供的 `simple_query()`、`jieba_query()` 函数以及 FTS5 自带的短语查询语法生成不同匹配方式的查询表达式了。

查询时同时利用**主索引表**与**补充的拼音索引表**，采用**分级排序**：  

| 匹配方式 | 索引表 | priority | 查询表达式 |
| --- | --- | --- | --- |
| 完整短语匹配 | 主索引表 | 0 | FTS5 Phrase Query |
| Jieba 词组匹配 | 主索引表 | 1 | `jieba_query(q)` |
| 单字宽松匹配 | 主索引表 | 2 | `simple_query(q)` |
| 拼音匹配 | 拼音索引表 | 3 | `simple_query(q)` |

排序及去重规则：

1. 按照 `priority` 升序排列，保证高优先级的匹配结果优先展示；
2. 同一张截图命中多个匹配级别时，仅保留最高优先级及该级别对应的 BM25 分数；
3. 同一级别的结果按照 BM25 相关度排序（SQLite FTS5 的 BM25 分数越小，相关度越高）；
4. 相关度相同时按创建时间以及 ID 倒序排列。

查询前需要构造以下 MATCH 表达式：

* `phrase_match`：将规范化后的 `q` 包裹在双引号中，并对内部双引号进行 FTS5 转义；
* `jieba_match`：通过 `jieba_query(q)` 生成；
* `simple_match`：通过 `simple_query(q)` 生成，同时用于单字宽松匹配和拼音匹配。

可能的**优化点**：

1. 纯中文查询跳过拼音匹配（只有查询里出现 ASCII 字母这种可能有拼音的情况时才查询拼音索引表）；
2. **按需决定**是否执行低优先级档查询:
    - 先查询 priority 0 （完整短语）
    - 如果从 cursor 开始拿到了 limit + 1 条，直接返回，低优先级的先不用查
    - 如果不足 limit + 1 条，启用 priority 1（jieba 查询）
    - 如果不足 limit + 1 条，再启用 priority 2（单字宽松）
    - 若仍不足，再启用 priority 3（拼音）

> [!TIP]
> 前端也可以进行优化，**查询结果可以直接缓存到本地**，这样前端重复查询实际上不用重复请求。

示例查询语句（仅供示范，不一定要按照这个实现，尤其是我们后面有按页启用低优先级档查询的设计）：  

```sql
SELECT
    s.id,
    s.image_id,
    s.image_path,
    s.image_url,
    s.subtitle,
    s.created_at
FROM ranked_hits AS h
JOIN anihonne_shots AS s ON s.id = h.shot_id
WHERE h.rn = 1
    -- 如有需要，在这里加入标签筛选条件
    AND (
        :cursor_priority IS NULL
        OR h.priority > :cursor_priority
        OR (
            h.priority = :cursor_priority
            AND h.score > :cursor_score
        )
        OR (
            h.priority = :cursor_priority
            AND h.score = :cursor_score
            AND s.created_at < :cursor_created_at
        )
        OR (
            h.priority = :cursor_priority
            AND h.score = :cursor_score
            AND s.created_at = :cursor_created_at
            AND s.id < :cursor_id
        )
    )
ORDER BY
    h.priority ASC,
    h.score ASC,
    s.created_at DESC,
    s.id DESC
LIMIT :fetch_limit;
```

> 可以看到 BM25 字段权重重复写了好几次，这里**可以提取成一个公共的易维护项**。  

初步的 BM25 字段权重设计：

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

* 拼音索引表只有 `subtitle` 字段，使用默认 BM25 权重即可

> [!TIP]
> 如果不同匹配方式生成了完全相同的 MATCH 表达式，则可以省略同一索引表中优先级较低的重复查询，以减少不必要的开销。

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
    AND (
        :cursor_usage_count IS NULL
        OR usage_count < :cursor_usage_count
        OR (
            usage_count = :cursor_usage_count
            AND type > :cursor_type
        )
        OR (
            usage_count = :cursor_usage_count
            AND type = :cursor_type
            AND label > :cursor_label
        )
    )
ORDER BY
    usage_count DESC,
    type ASC,
    label ASC
LIMIT :fetch_limit;
```

#### 4.3.2. q 非空时的查询

可使用 SQLite 内置的 `instr()` 函数进行包含匹配，匹配程度从高到低依次为：

1. 完全匹配
2. 前缀匹配
3. 包含匹配

同等匹配程度下按照标签使用频率降序排列。  

```sql
WITH matched_tags AS MATERIALIZED (
    SELECT
        id,
        type,
        label,
        usage_count,
        CASE
            WHEN label = :q THEN 0
            WHEN instr(label, :q) = 1 THEN 1
            ELSE 2
        END AS match_rank
    FROM anihonne_tags
    WHERE type IN (:type1, :type2)
        AND usage_count > 0
        AND instr(label, :q) > 0
)
SELECT id, type, label, usage_count
FROM matched_tags
WHERE :cursor_match_rank IS NULL
    OR match_rank > :cursor_match_rank
    OR (
        match_rank = :cursor_match_rank
        AND usage_count < :cursor_usage_count
    )
    OR (
        match_rank = :cursor_match_rank
        AND usage_count = :cursor_usage_count
        AND type > :cursor_type
    )
    OR (
        match_rank = :cursor_match_rank
        AND usage_count = :cursor_usage_count
        AND type = :cursor_type
        AND label > :cursor_label
    )
ORDER BY
    match_rank ASC,
    usage_count DESC,
    type ASC,
    label ASC
LIMIT :fetch_limit;
```