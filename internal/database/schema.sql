CREATE TABLE IF NOT EXISTS anihonne_shots (
    id INTEGER PRIMARY KEY,
    image_id TEXT NOT NULL UNIQUE,
    image_path TEXT NOT NULL,
    subtitle TEXT NOT NULL,
    annotations TEXT NOT NULL CHECK (json_valid(annotations)),
    image_url TEXT,
    created_at INTEGER NOT NULL DEFAULT (unixepoch())
);

-- 按创建时间分页时可以使用覆盖索引，id 用于同一秒内保持稳定顺序
CREATE INDEX IF NOT EXISTS idx_anihonne_shots_created_at
ON anihonne_shots(created_at DESC, id DESC);

-- simple 0 关闭拼音索引，主索引只保存原文，拼音由独立的索引表补充
CREATE VIRTUAL TABLE IF NOT EXISTS anihonne_shots_fts USING fts5(
    subtitle,
    emotions,
    actions,
    tones,
    objects,
    meaning,
    intents,
    search_queries,
    tokenize = 'simple 0'
);

-- 仅对字幕建立拼音索引，避免 AI 标签产生过多模糊命中
CREATE VIRTUAL TABLE IF NOT EXISTS anihonne_shots_pinyin_fts USING fts5(
    subtitle,
    tokenize = 'simple'
);

CREATE TABLE IF NOT EXISTS anihonne_tags (
    id INTEGER PRIMARY KEY,
    type TEXT NOT NULL CHECK (
        type IN ('emotions', 'actions', 'tones', 'objects')
    ),
    label TEXT NOT NULL CHECK (
        length(label) BETWEEN 1 AND 20
    ),
    usage_count INTEGER NOT NULL DEFAULT 0 CHECK (
        usage_count >= 0
    ),
    UNIQUE (type, label)
);

-- 同时服务按类型筛选与按使用频率排序
CREATE INDEX IF NOT EXISTS idx_tags_type_usage
ON anihonne_tags(type, usage_count DESC, label ASC);

CREATE TABLE IF NOT EXISTS anihonne_shots_tags_rel (
    shot_id INTEGER NOT NULL REFERENCES anihonne_shots(id)
        ON DELETE CASCADE,
    tag_id INTEGER NOT NULL REFERENCES anihonne_tags(id)
        ON DELETE CASCADE,
    PRIMARY KEY (shot_id, tag_id)
) WITHOUT ROWID;

CREATE INDEX IF NOT EXISTS idx_shot_tags_tag_id
ON anihonne_shots_tags_rel(tag_id);

-- 关联表是标签使用次数的唯一事实来源，由触发器自动维护
CREATE TRIGGER IF NOT EXISTS trg_shot_tags_insert
AFTER INSERT ON anihonne_shots_tags_rel
BEGIN
    UPDATE anihonne_tags
    SET usage_count = usage_count + 1
    WHERE id = NEW.tag_id;
END;

CREATE TRIGGER IF NOT EXISTS trg_shot_tags_delete
AFTER DELETE ON anihonne_shots_tags_rel
BEGIN
    UPDATE anihonne_tags
    SET usage_count = usage_count - 1
    WHERE id = OLD.tag_id;
END;
