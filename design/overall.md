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

对用户开放**仅一个接口**（目前是这样），用户传入一个查询字符串来检索动画截图。

[Search 部分设计](./search.md)  


<!-- 有颜文字、有英文

防图片撞车 (图像像素层面的相似度)

上传图片审核

限频 -->