package blogdb

import (
	"bytes"
	"context"
	"os"
	"path/filepath"
	"testing"
)

const fixture = `[
 {"slug":"b-post","section":"posts","path":"posts/b-post.md","title":"SQLite queries","date":"2025-02-01","tags":["sql","go"],"meta":{"link":"https://example.com/posts/b-post","excerpt":"About queries"},"body_md":"# Hello\n\nQuerying **SQLite** databases."},
 {"slug":"a-link","section":"links","path":"links/a-link.md","title":"A link","date":"2024-01-01","tags":["go"],"meta":{"link":"https://example.com/links/a-link"},"body_md":"Some link text"},
 {"slug":"a-link","section":"til","path":"til/a-link.md","title":"Same slug","date":"0001-01-01","tags":[],"meta":{},"body_md":"til body"},
 {"slug":"a-link","section":"links","path":"links/a-link.md","title":"Dup path","date":"2024-01-02","tags":[],"meta":{},"body_md":"dup"}
]`

func buildFixture(t *testing.T) string {
	t.Helper()
	out := filepath.Join(t.TempDir(), "s3g.db")
	if err := Build(context.Background(), []byte(fixture), out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestBuildDeterministic(t *testing.T) {
	a, _ := os.ReadFile(buildFixture(t))
	b, _ := os.ReadFile(buildFixture(t))
	if !bytes.Equal(a, b) {
		t.Fatal("two builds of the same input differ")
	}
}

func TestBuildContents(t *testing.T) {
	db, err := Open(buildFixture(t))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	db.SQL.QueryRow(`SELECT COUNT(*) FROM posts`).Scan(&n)
	if n != 3 {
		t.Fatalf("posts = %d, want 3 (duplicate path dropped)", n)
	}
	var date any
	db.SQL.QueryRow(`SELECT date FROM posts WHERE section='til'`).Scan(&date)
	if date != nil {
		t.Fatalf("zero date stored as %v, want NULL", date)
	}
	var title string
	if err := db.SQL.QueryRow(`SELECT p.title FROM posts_fts JOIN posts p ON p.id = posts_fts.rowid WHERE posts_fts MATCH 'query'`).Scan(&title); err != nil || title != "SQLite queries" {
		t.Fatalf("fts: %q %v", title, err)
	}
	var rank float64
	if err := db.SQL.QueryRow(`SELECT -bm25(posts_fts, 10, 3, 1) FROM posts_fts WHERE posts_fts MATCH 'sqlite'`).Scan(&rank); err != nil || rank <= 0 {
		t.Fatalf("bm25 = %v, %v", rank, err)
	}
	var tags int
	db.SQL.QueryRow(`SELECT posts FROM tag_counts WHERE tag='go'`).Scan(&tags)
	if tags != 2 {
		t.Fatalf("go tag posts = %d, want 2", tags)
	}
	var html string
	db.SQL.QueryRow(`SELECT markdown(body_md) FROM posts WHERE slug='b-post'`).Scan(&html)
	if html != "<h1>Hello</h1>\n<p>Querying <strong>SQLite</strong> databases.</p>\n" {
		t.Fatalf("markdown = %q", html)
	}
	if _, err := db.SQL.Exec(`DELETE FROM posts`); err == nil {
		t.Fatal("write succeeded on read-only handle")
	}
}

// The layers under sqlguard: even SQL the guard lets through (or a guard
// bug) cannot write, attach, change query_only or load code.
func TestConnRefusesWritesAndExtensions(t *testing.T) {
	path := buildFixture(t)
	db, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	c, err := db.Conn(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	before, _ := os.ReadFile(path)
	for _, q := range []string{
		`SELECT "load_extension"('/tmp/x.so')`,
		"DELETE FROM posts",
		"PRAGMA query_only = 0",
		"ATTACH DATABASE '" + filepath.Join(t.TempDir(), "x.db") + "' AS x",
		"VACUUM INTO '" + filepath.Join(t.TempDir(), "copy.db") + "'",
	} {
		if _, err := c.ExecContext(ctx, q); err == nil && q != "PRAGMA query_only = 0" {
			t.Errorf("%s: no error", q)
		}
	}
	if _, err := c.ExecContext(ctx, "UPDATE posts SET title = 'x'"); err == nil {
		t.Error("write allowed after PRAGMA query_only = 0")
	}
	if after, _ := os.ReadFile(path); !bytes.Equal(before, after) {
		t.Fatal("database file changed")
	}
}
