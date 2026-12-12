package main

import (
	"bytes"
	"context"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/api"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
)

const fixture = `[
 {"slug":"http-query","section":"posts","path":"posts/http-query.md","title":"The HTTP QUERY method","date":"2025-06-01","tags":["http","go"],"meta":{"link":"https://example.com/posts/http-query","excerpt":"Safe reads with a body"},"body_md":"# QUERY\n\nA *safe* method with a body."},
 {"slug":"sqlite-fts","section":"til","path":"til/sqlite-fts.md","title":"SQLite full text search","date":"2024-03-02","tags":["sql"],"meta":{},"body_md":"Use fts5 for search."},
 {"slug":"same","section":"links","path":"links/same.md","title":"Same A","date":"2023-01-01","tags":[],"meta":{},"body_md":"a"},
 {"slug":"same","section":"til","path":"til/same.md","title":"Same B","date":"2023-01-02","tags":[],"meta":{},"body_md":"b"}
]`

type cli struct {
	t    *testing.T
	url  string
	home string
	env  map[string]string
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	dir := t.TempDir()
	path := filepath.Join(dir, "server.db")
	if err := blogdb.Build(context.Background(), []byte(fixture), path); err != nil {
		t.Fatal(err)
	}
	db, err := blogdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	srv, _ := api.New(db, api.Options{})
	ts := httptest.NewServer(srv)
	t.Cleanup(func() { ts.Close(); db.Close() })
	home := filepath.Join(dir, "home")
	return &cli{t: t, url: ts.URL, home: home, env: map[string]string{"HOME": home, "S3G_URL": ts.URL}}
}

// run runs s3g with args and stdin, and returns stdout, stderr and the
// exit code.
func (c *cli) run(stdin string, args ...string) (string, string, int) {
	var out, errb bytes.Buffer
	code := run(args, strings.NewReader(stdin), &out, &errb, func(k string) string { return c.env[k] })
	return out.String(), errb.String(), code
}

func (c *cli) ok(stdin string, args ...string) string {
	c.t.Helper()
	out, errs, code := c.run(stdin, args...)
	if code != 0 {
		c.t.Fatalf("s3g %v: exit %d\nstderr: %s", args, code, errs)
	}
	return out
}

func TestQuery(t *testing.T) {
	c := newCLI(t)
	if out := c.ok("", "query", "SELECT section, COUNT(*) AS n FROM posts GROUP BY section ORDER BY section"); out != "section\tn\nlinks\t1\nposts\t1\ntil\t2\n" {
		t.Fatalf("tsv %q", out)
	}
	if out := c.ok("", "query", "--csv", "SELECT 'a,b' AS x, NULL AS y"); out != "x,y\n\"a,b\",\n" {
		t.Fatalf("csv %q", out)
	}
	if out := c.ok("", "query", "--ndjson", "SELECT 1 AS a, 'x' AS b"); out != "{\"a\":1,\"b\":\"x\"}\n" {
		t.Fatalf("ndjson %q", out)
	}
	if out := c.ok("", "query", "--json", "SELECT 1 AS a"); !strings.Contains(out, `"rows":[[1]]`) {
		t.Fatalf("json %q", out)
	}
	if out := c.ok("SELECT 41 + 1 AS answer;", "query"); out != "answer\n42\n" {
		t.Fatalf("stdin %q", out)
	}
	if out := c.ok("SELECT 'piped' AS x"); out != "x\npiped\n" {
		t.Fatalf("root with piped stdin %q", out)
	}
	file := filepath.Join(t.TempDir(), "q.sql")
	os.WriteFile(file, []byte("SELECT title FROM posts WHERE section = 'posts'"), 0o644)
	if out := c.ok("", "query", "-f", file); out != "title\nThe HTTP QUERY method\n" {
		t.Fatalf("file %q", out)
	}
	if out := c.ok("", "query", "-p", "til", "-p", "1", "SELECT slug FROM posts WHERE section = ? ORDER BY slug LIMIT ?"); out != "slug\nsame\n" {
		t.Fatalf("params %q", out)
	}
	if out := c.ok("", "query", "-n", "s=posts", "SELECT slug FROM posts WHERE section = :s"); out != "slug\nhttp-query\n" {
		t.Fatalf("named %q", out)
	}
	_, errs, code := c.run("", "query", "DELETE FROM posts")
	if code != exitInvalid || !strings.Contains(errs, "Query rejected: only SELECT") {
		t.Fatalf("rejected: %d %q", code, errs)
	}
	_, errs, code = c.run("", "query", "SELECT nope FROM posts")
	if code != exitInvalid || !strings.Contains(errs, "no such column: nope") {
		t.Fatalf("sql error: %d %q", code, errs)
	}
	if _, _, code = c.run("", "query", "--json", "--csv", "SELECT 1"); code != exitUsage {
		t.Fatalf("conflicting flags: %d", code)
	}
	if _, _, code = c.run("", "query", "-p", "1", "-n", "a=1", "SELECT 1"); code != exitUsage {
		t.Fatalf("param and named: %d", code)
	}
	if _, _, code = c.run("", "frobnicate"); code != exitUsage {
		t.Fatalf("unknown command: %d", code)
	}
	if _, _, code = c.run("", "--url", "http://127.0.0.1:1", "query", "SELECT 1"); code != exitUnavailable {
		t.Fatalf("unreachable server: %d", code)
	}
}

func TestPosts(t *testing.T) {
	c := newCLI(t)
	if out := c.ok("", "posts", "ls"); out != "key\tdate\ttitle\nposts/http-query\t2025-06-01\tThe HTTP QUERY method\ntil/sqlite-fts\t2024-03-02\tSQLite full text search\ntil/same\t2023-01-02\tSame B\nlinks/same\t2023-01-01\tSame A\n" {
		t.Fatalf("ls %q", out)
	}
	if out := c.ok("", "posts", "ls", "--tag", "go", "--since", "2025-01-01"); !strings.Contains(out, "posts/http-query") || strings.Count(out, "\n") != 2 {
		t.Fatalf("tag+since %q", out)
	}
	if out := c.ok("", "posts", "ls", "--all-tags", "go,http", "--fields", "key,tags"); out != "key\ttags\nposts/http-query\thttp, go\n" {
		t.Fatalf("all-tags %q", out)
	}
	if out := c.ok("", "posts", "ls", "--section", "til", "--limit", "1", "--all", "--ndjson", "--fields", "key"); out != "{\"key\":\"til/sqlite-fts\"}\n{\"key\":\"til/same\"}\n" {
		t.Fatalf("pages %q", out)
	}
	if _, errs, code := c.run("", "posts", "ls", "--since", "yesterday"); code != exitInvalid || !strings.Contains(errs, "since: must be a date") {
		t.Fatalf("bad since: %d %q", code, errs)
	}
	if out := c.ok("", "posts", "get", "http-query"); out != "# QUERY\n\nA *safe* method with a body.\n" {
		t.Fatalf("get %q", out)
	}
	if out := c.ok("", "posts", "get", "posts/http-query", "--html"); out != "<h1>QUERY</h1>\n<p>A <em>safe</em> method with a body.</p>\n" {
		t.Fatalf("get html %q", out)
	}
	if out := c.ok("", "posts", "get", "posts/http-query", "--json"); !strings.Contains(out, `"url": "https://example.com/posts/http-query"`) {
		t.Fatalf("get json %q", out)
	}
	_, errs, code := c.run("", "posts", "get", "same")
	if code != exitNotFound || !strings.Contains(errs, "links/same, til/same") {
		t.Fatalf("ambiguous: %d %q", code, errs)
	}
	if _, _, code = c.run("", "posts", "get", "nope"); code != exitNotFound {
		t.Fatalf("missing: %d", code)
	}
	if out := c.ok("", "search", "method"); out != "key\tdate\ttitle\tsnippet\nposts/http-query\t2025-06-01\tThe HTTP QUERY method\tThe HTTP QUERY [method]\n" {
		t.Fatalf("search %q", out)
	}
}

func TestMetaCommands(t *testing.T) {
	c := newCLI(t)
	out := c.ok("", "schema")
	if !strings.Contains(out, "posts (table)") || !strings.Contains(out, "posts_fts (virtual)") || !strings.Contains(out, "functions markdown") {
		t.Fatalf("schema %q", out)
	}
	if out := c.ok("", "schema", "tags", "--sql"); out != "CREATE TABLE tags (\n  id  INTEGER PRIMARY KEY,\n  tag TEXT NOT NULL UNIQUE\n);\n" {
		t.Fatalf("schema sql %q", out)
	}
	if _, _, code := c.run("", "schema", "nope"); code != exitNotFound {
		t.Fatalf("schema nope: %d", code)
	}
	if out := c.ok("", "stats"); !strings.Contains(out, "posts       4") || !strings.Contains(out, "2025    1 ") {
		t.Fatalf("stats %q", out)
	}
	out = c.ok("", "render", "--share", "SELECT slug, section FROM posts WHERE section = 'posts'")
	if !strings.HasPrefix(out, "https://s3g.meetgor.com/public/render.html#payload=") {
		t.Fatalf("render share %q", out)
	}
	if out := c.ok("", "render", "--title", "Mine", "SELECT 'Hi' AS title, 'x' AS body_md"); !strings.Contains(out, "<title>Mine</title>") || !strings.Contains(out, "<h1>Hi</h1>") {
		t.Fatalf("render html %q", out)
	}
	if out := c.ok("", "completion", "bash"); !strings.Contains(out, "__start_s3g") {
		t.Fatal("no bash completion")
	}
	if out := c.ok("", "--help"); !strings.Contains(out, "Exit codes:") || !strings.Contains(out, "S3G_URL") {
		t.Fatalf("help %q", out)
	}
}

func TestOffline(t *testing.T) {
	c := newCLI(t)
	_, errs, code := c.run("", "--offline", "stats")
	if code != exitUnavailable || !strings.Contains(errs, "run `s3g pull` first") {
		t.Fatalf("offline before pull: %d %q", code, errs)
	}
	if out := c.ok("", "pull"); !strings.Contains(out, "pulled "+filepath.Join(c.home, ".local/share/s3g/s3g.db")) {
		t.Fatalf("pull %q", out)
	}
	if out := c.ok("", "pull"); !strings.Contains(out, "is up to date") {
		t.Fatalf("second pull %q", out)
	}
	// No server from here on.
	c.env["S3G_URL"] = "http://127.0.0.1:1"
	c.env["S3G_OFFLINE"] = "1"
	if out := c.ok("", "query", "SELECT COUNT(*) AS n FROM posts"); out != "n\n4\n" {
		t.Fatalf("offline query %q", out)
	}
	if out := c.ok("", "search", "fts5", "--fields", "key"); out != "key\ntil/sqlite-fts\n" {
		t.Fatalf("offline search %q", out)
	}
	if out := c.ok("", "posts", "get", "til/sqlite-fts"); out != "Use fts5 for search.\n" {
		t.Fatalf("offline get %q", out)
	}
	if out := c.ok("", "render", "--share", "SELECT 1 AS x"); !strings.Contains(out, "#payload=") {
		t.Fatalf("offline render %q", out)
	}
	// Config file.
	delete(c.env, "S3G_OFFLINE")
	cfg := filepath.Join(c.home, ".config/s3g/config")
	os.MkdirAll(filepath.Dir(cfg), 0o755)
	os.WriteFile(cfg, []byte("# s3g\noffline = true\n"), 0o644)
	if out := c.ok("", "query", "SELECT 1 AS one"); out != "one\n1\n" {
		t.Fatalf("config offline %q", out)
	}
	os.WriteFile(cfg, []byte("colour = blue\n"), 0o644)
	if _, errs, code := c.run("", "stats"); code != exitUsage || !strings.Contains(errs, `unknown key "colour"`) {
		t.Fatalf("bad config: %d %q", code, errs)
	}
}

func TestShell(t *testing.T) {
	c := newCLI(t)
	in := "SELECT section\n  FROM posts\n  WHERE slug = 'same'\n  ORDER BY section;\n.mode csv\nSELECT 'a;b' AS x;\n.mode ndjson\nSELECT 1 AS n;\nDELETE FROM posts;\n.nope\nSELECT 2 AS last;\n"
	out, errs, code := c.run(in, "shell")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, errs)
	}
	want := "section\nlinks\ntil\nx\na;b\n{\"n\":1}\n{\"last\":2}\n"
	if out != want {
		t.Fatalf("shell output\n%q\nwant\n%q", out, want)
	}
	if !strings.Contains(errs, "Query rejected") || !strings.Contains(errs, "unknown command .nope") {
		t.Fatalf("shell errors %q", errs)
	}
}

func TestCompleter(t *testing.T) {
	c := newCLI(t)
	a := newApp(strings.NewReader(""), &bytes.Buffer{}, &bytes.Buffer{}, func(k string) string { return c.env[k] })
	a.cfg, _ = loadConfig(a.getenv)
	complete := a.completer(context.Background())
	head, got, tail := complete("select word_c from p", 13)
	if head != "select " || tail != " from p" || len(got) != 1 || got[0] != "word_count" {
		t.Fatalf("columns: %q %v %q", head, got, tail)
	}
	_, got, _ = complete("SELECT * FROM tag_", 18)
	if strings.Join(got, ",") != "tag_counts,tag_id" {
		t.Fatalf("tables: %v", got)
	}
	_, got, _ = complete("sel", 3)
	if strings.Join(got, ",") != "select" {
		t.Fatalf("keywords: %v", got)
	}
}
