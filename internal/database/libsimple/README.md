# libsimple

本目录的 `simple.dll` 与 `libsimple.so` 来自 [wangfenjin/simple](https://github.com/wangfenjin/simple) 的 v0.7.1 Release：

- `simple.dll`：取自 `libsimple-windows-x64.zip`
- `libsimple.so`：取自 `libsimple-linux-ubuntu-latest.zip`
- `dict/`：取自 `libsimple-linux-ubuntu-latest.zip`，是 simple 构建时拉取的 [yanyiwu/cppjieba](https://github.com/yanyiwu/cppjieba) 词典，对应提交 `194c144d8b5ed1baf3190d07c5226e804454ab47`
- Release 页面：<https://github.com/wangfenjin/simple/releases/tag/v0.7.1>

simple 扩展主要用于 SQLite FTS5 的中文分词与拼音检索，`dict/` 下的词典供 `jieba_query()` 使用。`internal/database/database.go` 通过 `go:embed` 将动态库和词典内嵌到程序中，运行时释放到缓存目录后交给 `mattn/go-sqlite3` 加载。动态库文件名需保持不变，以便 SQLite 从中推导扩展入口 `sqlite3_simple_init`。

simple 的许可信息见同目录的 [`LICENSE`](./LICENSE)，cppjieba 词典的许可信息见 [`dict/LICENSE`](./dict/LICENSE)。
