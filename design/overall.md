# AniHonne 总体设计

AniHonne 旨在增强 [bitinn/animeshot2](https://github.com/bitinn/animeshot2) 的搜索功能，让用户能更容易搜索到想要的动画截图。

程序分为 `search` 和 `catalog` 两部分服务，其中编目部分 (catalog) 用于定期从 animeshot 更新图像数据库；搜索 (search) 部分则供用户查询。

## catalog

编目部分重在数据预处理，在入库时就尽量完成复杂的计算，而让在线查询尽量廉价一些。这一部分主要负责两件事:  

1. animeshot2 最新图像的爬取，以特定结构存放到本地；
2. 图像的语义识别和标记；
3. 构建索引。

[Catalog 部分设计](./catalog.md)  

> 就算以后 [animeshot 官方站](https://as2.bitinn.net/)不继续运营了，我们也可以给 catalog 新增 `catalog serve` 以及图像上传功能来独立运作，不过那是后话了。

## search

对用户开放**查询接口**（目前是这样），一个用于让用户查询现有标签，另一个则让用户可以传入一个查询字符串来检索动画截图。

[Search 部分设计](./search.md)  

## 目录结构初步划分

```bash
AniHonne/
├── go.mod
├── go.sum
│
├── catalog/
│   ├── main.go          # CLI 入口
│   ├── config.go        # catalog 专属配置
│   ├── sync.go          # catalog sync
│   ├── import.go        # catalog import-legacy
│   ├── delete.go        # catalog delete
│   ├── optimize.go      # catalog optimize
│   ├── crawler.go       # AnimeShot 数据抓取
│   ├── model.go         # 多模态 API 调用
│   ├── prompt.txt       # 标注提示词，可用 go:embed 嵌入
│   └── index.go         # 标注结果处理及索引写入
│
├── search/
│   ├── main.go          # HTTP 服务入口
│   ├── config.go        # search 专属配置
│   ├── server.go        # 路由注册及公共响应
│   ├── query.go         # POST /v1/query
│   ├── tags.go          # GET /v1/tags
│   └── ratelimit.go     # 接口限频
│
├── internal/
│   ├── database/
│   │   ├── database.go  # SQLite 连接、扩展加载
│   │   └── schema.sql   # 建表、索引及触发器，可用 go:embed 嵌入
│   ├── normalize/
│   │   └── normalize.go # 文本规范化
│   └── storage/
│       ├── storage.go   # 存储公共逻辑
│       ├── local.go     # 本地存储
│       └── s3.go        # S3 存储
│
...
```

以上仅为初步设计。整体结构划分不用太复杂，**由 `internal` 包共享一些共用逻辑**。`catalog` 和 `search` 为两个独立的 main package。

* `internal` 包内还可以有 `utils` 包这种承载一些共用的小工具方法的包。

整体共用一套依赖管理。  
