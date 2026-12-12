-- s3g database schema, version 2.
--
-- One file, data/s3g.db, is built from data/posts.json by `s3g db build`.
-- The browser shell (sql.js), the HTTP API and the CLI all read it.
--
-- Full-text search: posts_fts is an FTS5 table (API and CLI). sql.js, which
-- runs the browser shell, has no FTS5, so the shell creates a TEMP FTS4
-- table with the same name on first use. TEMP shadows MAIN for unqualified
-- names, so `posts_fts MATCH '...'` joined on rowid works everywhere.
-- bm25() and the rank column are FTS5 only.

PRAGMA user_version = 2;

-- One row per post. Columns up to body_md match schema version 1.
CREATE TABLE posts (
  id          INTEGER PRIMARY KEY,
  slug        TEXT NOT NULL,
  section     TEXT NOT NULL,
  path        TEXT NOT NULL UNIQUE,
  title       TEXT,
  date        TEXT,                        -- YYYY-MM-DD, NULL if unknown
  tags_json   TEXT NOT NULL DEFAULT '[]',  -- JSON array of strings
  meta_json   TEXT NOT NULL DEFAULT '{}',  -- JSON object from the feed
  body_md     TEXT NOT NULL DEFAULT '',
  url         TEXT,                        -- canonical URL on the blog
  description TEXT,                        -- feed excerpt
  word_count  INTEGER NOT NULL DEFAULT 0,
  UNIQUE (section, slug)
);
CREATE INDEX posts_date ON posts (date DESC, id DESC);
CREATE INDEX posts_section_date ON posts (section, date DESC, id DESC);
CREATE INDEX posts_slug ON posts (slug);

CREATE TABLE tags (
  id  INTEGER PRIMARY KEY,
  tag TEXT NOT NULL UNIQUE
);

CREATE TABLE post_tags (
  post_id INTEGER NOT NULL REFERENCES posts (id),
  tag_id  INTEGER NOT NULL REFERENCES tags (id),
  PRIMARY KEY (post_id, tag_id)
) WITHOUT ROWID;
CREATE INDEX post_tags_tag ON post_tags (tag_id, post_id);

-- External-content FTS5 index over posts. rowid = posts.id.
-- Search:  SELECT p.title FROM posts_fts JOIN posts p ON p.id = posts_fts.rowid
--          WHERE posts_fts MATCH 'sqlite' ORDER BY rank;
CREATE VIRTUAL TABLE posts_fts USING fts5 (
  title, description, body_md,
  content = 'posts', content_rowid = 'id',
  tokenize = 'porter unicode61 remove_diacritics 2'
);

CREATE VIEW sections AS
  SELECT section, COUNT(*) AS posts, MIN(date) AS first_date, MAX(date) AS last_date
  FROM posts GROUP BY section;

CREATE VIEW tag_counts AS
  SELECT t.tag, COUNT(pt.post_id) AS posts
  FROM tags t LEFT JOIN post_tags pt ON pt.tag_id = t.id
  GROUP BY t.id;

-- Build facts: schema_version, source_sha256, posts.
CREATE TABLE meta (
  key   TEXT PRIMARY KEY,
  value TEXT NOT NULL
) WITHOUT ROWID;
