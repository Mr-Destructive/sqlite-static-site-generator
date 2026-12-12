// Package blogdb builds and opens the s3g SQLite database.
package blogdb

import (
	"context"
	"crypto/sha256"
	"database/sql"
	_ "embed"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
)

// SchemaVersion is stored in PRAGMA user_version and the meta table.
const SchemaVersion = 2

//go:embed schema.sql
var SchemaSQL string

// Post is one entry of data/posts.json, as written by scripts/sync.
type Post struct {
	Slug    string         `json:"slug"`
	Section string         `json:"section"`
	Path    string         `json:"path"`
	Title   string         `json:"title"`
	Date    string         `json:"date"`
	Tags    []string       `json:"tags"`
	Meta    map[string]any `json:"meta"`
	BodyMD  string         `json:"body_md"`
}

var dateRe = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)

// normDate returns a YYYY-MM-DD date, or "" if the value is missing or a
// zero time (the feed emits 0001-01-01 for posts without a date).
func normDate(s string) string {
	s = strings.TrimSpace(s)
	if len(s) > 10 {
		s = s[:10]
	}
	if !dateRe.MatchString(s) || s == "0001-01-01" {
		return ""
	}
	return s
}

func metaString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if v, ok := m[k].(string); ok && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func nullable(s string) any {
	if s == "" {
		return nil
	}
	return s
}

// Build writes a fresh database built from posts.json content to out.
// The output is deterministic: the same input gives the same bytes.
func Build(ctx context.Context, postsJSON []byte, out string) error {
	var posts []Post
	if err := json.Unmarshal(postsJSON, &posts); err != nil {
		return fmt.Errorf("parse posts json: %w", err)
	}
	for i := range posts {
		p := &posts[i]
		p.Section = strings.TrimSpace(p.Section)
		p.Slug = strings.Trim(strings.TrimSpace(p.Slug), "/")
		if p.Section == "" {
			p.Section = "posts"
		}
		if p.Path == "" {
			p.Path = p.Section + "/" + p.Slug + ".md"
		}
		p.Date = normDate(p.Date)
	}
	// Oldest first, so ids only grow as new posts arrive.
	sort.SliceStable(posts, func(i, j int) bool {
		if posts[i].Date != posts[j].Date {
			return posts[i].Date < posts[j].Date
		}
		return posts[i].Path < posts[j].Path
	})

	sum := sha256.Sum256(postsJSON)
	tmp := out + ".tmp"
	_ = os.Remove(tmp)
	if err := os.MkdirAll(filepath.Dir(out), 0o755); err != nil {
		return err
	}
	if err := build(ctx, posts, hex.EncodeToString(sum[:]), tmp); err != nil {
		_ = os.Remove(tmp)
		return err
	}
	return os.Rename(tmp, out)
}

func build(ctx context.Context, posts []Post, sourceSum, path string) error {
	db, err := sql.Open("sqlite", "file:"+path+"?_pragma=journal_mode(off)&_pragma=synchronous(off)")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)

	if _, err := db.ExecContext(ctx, "PRAGMA page_size = 4096"); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, SchemaSQL); err != nil {
		return fmt.Errorf("schema: %w", err)
	}
	tx, err := db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()

	insPost, err := tx.PrepareContext(ctx, `INSERT INTO posts
		(slug, section, path, title, date, tags_json, meta_json, body_md, url, description, word_count)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT DO NOTHING`)
	if err != nil {
		return err
	}
	insTag, err := tx.PrepareContext(ctx, `INSERT INTO tags (tag) VALUES (?)
		ON CONFLICT (tag) DO UPDATE SET tag = excluded.tag RETURNING id`)
	if err != nil {
		return err
	}
	insPostTag, err := tx.PrepareContext(ctx, `INSERT OR IGNORE INTO post_tags (post_id, tag_id) VALUES (?, ?)`)
	if err != nil {
		return err
	}

	count := 0
	for _, p := range posts {
		tags := cleanTags(p.Tags)
		tagsJSON, _ := json.Marshal(tags)
		meta := p.Meta
		if meta == nil {
			meta = map[string]any{}
		}
		metaJSON, _ := json.Marshal(meta) // map keys are sorted
		res, err := insPost.ExecContext(ctx,
			p.Slug, p.Section, p.Path, nullable(p.Title), nullable(p.Date),
			string(tagsJSON), string(metaJSON), p.BodyMD,
			nullable(metaString(meta, "link", "url")),
			nullable(metaString(meta, "description", "excerpt")),
			len(strings.Fields(p.BodyMD)))
		if err != nil {
			return fmt.Errorf("insert %s: %w", p.Path, err)
		}
		if n, _ := res.RowsAffected(); n == 0 {
			continue // duplicate path or (section, slug)
		}
		count++
		postID, _ := res.LastInsertId()
		for _, t := range tags {
			var tagID int64
			if err := insTag.QueryRowContext(ctx, t).Scan(&tagID); err != nil {
				return fmt.Errorf("insert tag %q: %w", t, err)
			}
			if _, err := insPostTag.ExecContext(ctx, postID, tagID); err != nil {
				return err
			}
		}
	}

	for _, stmt := range []string{
		`INSERT INTO posts_fts (posts_fts) VALUES ('rebuild')`,
		`INSERT INTO posts_fts (posts_fts) VALUES ('optimize')`,
	} {
		if _, err := tx.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("fts: %w", err)
		}
	}
	for k, v := range map[string]string{
		"schema_version": strconv.Itoa(SchemaVersion),
		"source_sha256":  sourceSum,
		"posts":          strconv.Itoa(count),
	} {
		if _, err := tx.ExecContext(ctx, `INSERT INTO meta (key, value) VALUES (?, ?)`, k, v); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return err
	}
	if _, err := db.ExecContext(ctx, "VACUUM"); err != nil {
		return err
	}
	return db.Close()
}

func cleanTags(in []string) []string {
	out := []string{}
	seen := map[string]bool{}
	for _, t := range in {
		t = strings.TrimSpace(t)
		if t == "" || seen[t] {
			continue
		}
		seen[t] = true
		out = append(out, t)
	}
	return out
}
