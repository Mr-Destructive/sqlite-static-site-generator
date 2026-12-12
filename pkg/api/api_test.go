package api

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/render"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

// fixturePosts returns 45 posts over three sections and three years, plus
// one slug shared by two sections.
func fixturePosts() []byte {
	var posts []map[string]any
	sections := []string{"posts", "links", "til"}
	for i := 0; i < 45; i++ {
		sec := sections[i%3]
		tags := []string{}
		if i%2 == 0 {
			tags = append(tags, "go")
		}
		if i%5 == 0 {
			tags = append(tags, "sql")
		}
		body := fmt.Sprintf("Post number %d.\n\nSome **text** here.", i)
		if i == 7 {
			body = "All about SQLite full text search and queries."
		}
		posts = append(posts, map[string]any{
			"slug": fmt.Sprintf("post-%02d", i), "section": sec,
			"path":    fmt.Sprintf("%s/post-%02d.md", sec, i),
			"title":   fmt.Sprintf("Post %02d", i),
			"date":    fmt.Sprintf("%d-%02d-%02d", 2023+i%3, 1+i%12, 1+i%28),
			"tags":    tags,
			"meta":    map[string]any{"link": fmt.Sprintf("https://example.com/%s/post-%02d", sec, i), "excerpt": "Excerpt " + fmt.Sprint(i)},
			"body_md": body,
		})
	}
	posts = append(posts, map[string]any{"slug": "post-01", "section": "posts", "path": "posts/post-01.md",
		"title": "Duplicate slug", "date": "2022-06-01", "tags": []string{}, "meta": map[string]any{}, "body_md": "dup"})
	b, _ := json.Marshal(posts)
	return b
}

type env struct {
	srv  *httptest.Server
	spec *spec
	db   *blogdb.DB
}

func newEnv(t *testing.T) *env {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s3g.db")
	if err := blogdb.Build(context.Background(), fixturePosts(), path); err != nil {
		t.Fatal(err)
	}
	db, err := blogdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	s, err := New(db, Options{Timeout: 300 * time.Millisecond})
	if err != nil {
		t.Fatal(err)
	}
	e := &env{srv: httptest.NewServer(s), spec: loadSpec(t), db: db}
	t.Cleanup(func() { e.srv.Close(); db.Close() })
	return e
}

// do sends a request and checks the response against the spec.
func (e *env) do(t *testing.T, method, target string, hdr map[string]string, body string) (*http.Response, []byte) {
	t.Helper()
	req, err := http.NewRequest(method, e.srv.URL+target, strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b := readAll(t, resp.Body)
	u, _ := url.Parse(target)
	if method != http.MethodOptions || e.spec.hasOptions(u.Path) {
		e.spec.check(t, method, u.Path, resp, b)
	}
	return resp, b
}

func (s *spec) hasOptions(path string) bool {
	_, op := s.operation(path, http.MethodOptions)
	return op != nil
}

func wantStatus(t *testing.T, resp *http.Response, body []byte, want int) {
	t.Helper()
	if resp.StatusCode != want {
		t.Fatalf("status %d, want %d; body: %s", resp.StatusCode, want, body)
	}
}

func problemType(t *testing.T, body []byte) string {
	t.Helper()
	var p s3g.Problem
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatalf("not a problem: %s", body)
	}
	return strings.TrimPrefix(p.Type, problemTypeBase)
}

var sqlCT = map[string]string{"Content-Type": s3g.MediaSQL}
var jsonCT = map[string]string{"Content-Type": s3g.MediaJSON}

func TestAPI(t *testing.T) {
	e := newEnv(t)

	t.Run("query guard", func(t *testing.T) {
		for _, q := range []string{
			"DELETE FROM posts",
			"UPDATE posts SET title = 'x'",
			"INSERT INTO tags(tag) VALUES ('x')",
			"DROP TABLE posts",
			"PRAGMA writable_schema = 1",
			"ATTACH DATABASE ':memory:' AS x",
			"SELECT 1; SELECT 2",
			"SELECT 1; DELETE FROM posts",
			"WITH x AS (SELECT 1) DELETE FROM posts",
			"SELECT load_extension('x')",
			"VACUUM INTO '/tmp/x.db'",
		} {
			resp, body := e.do(t, s3g.MethodQuery, "/v1/query", sqlCT, q)
			wantStatus(t, resp, body, 422)
			if got := problemType(t, body); got != "sql-rejected" {
				t.Errorf("%q: problem %s, want sql-rejected", q, got)
			}
		}
		var n int
		e.db.SQL.QueryRow("SELECT COUNT(*) FROM posts").Scan(&n)
		if n != 46 {
			t.Fatalf("posts = %d after write attempts", n)
		}
	})

	t.Run("runaway queries", func(t *testing.T) {
		start := time.Now()
		resp, body := e.do(t, s3g.MethodQuery, "/v1/query", sqlCT,
			"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT count(*) FROM c")
		wantStatus(t, resp, body, 422)
		if got := problemType(t, body); got != "query-timeout" {
			t.Fatalf("problem %s, want query-timeout", got)
		}
		if d := time.Since(start); d > 3*time.Second {
			t.Fatalf("timeout took %s", d)
		}
		// Endless rows stop at the row cap.
		resp, body = e.do(t, "GET", "/v1/query?max_rows=50&sql="+url.QueryEscape(
			"WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x + 1 FROM c) SELECT x FROM c"), nil, "")
		wantStatus(t, resp, body, 200)
		var res s3g.QueryResult
		json.Unmarshal(body, &res)
		if !res.Truncated || res.RowCount != 50 || resp.Header.Get("S3G-Truncated") != "true" {
			t.Fatalf("truncated=%v rows=%d header=%q", res.Truncated, res.RowCount, resp.Header.Get("S3G-Truncated"))
		}
		// Huge values hit SQLITE_LIMIT_LENGTH.
		resp, body = e.do(t, s3g.MethodQuery, "/v1/query", sqlCT, "SELECT length(zeroblob(100000000))")
		wantStatus(t, resp, body, 422)
	})

	t.Run("query bodies", func(t *testing.T) {
		resp, body := e.do(t, s3g.MethodQuery, "/v1/query", jsonCT,
			`{"sql": "SELECT COUNT(*) AS n FROM posts WHERE section = :sec AND date >= :since", "params": {"sec": "til", ":since": "2026-01-01"}}`)
		wantStatus(t, resp, body, 200)
		if !strings.Contains(string(body), `"rows":[[0]]`) {
			t.Fatalf("named params: %s", body)
		}
		resp, body = e.do(t, s3g.MethodQuery, "/v1/query", jsonCT,
			`{"sql": "SELECT slug FROM posts WHERE section = ? ORDER BY slug LIMIT ?", "params": ["til", 2]}`)
		wantStatus(t, resp, body, 200)
		var res s3g.QueryResult
		json.Unmarshal(body, &res)
		if res.RowCount != 2 || res.Rows[0][0] != "post-02" || res.Columns[0].Name != "slug" || *res.Columns[0].Type != "TEXT" {
			t.Fatalf("result %+v", res)
		}
		if ct := resp.Header.Get("Accept-Query"); ct != "application/sql, application/json" {
			t.Fatalf("Accept-Query %q", ct)
		}

		cases := []struct {
			hdr  map[string]string
			body string
			code int
			kind string
		}{
			{nil, "SELECT 1", 400, "missing-content-type"},
			{map[string]string{"Content-Type": "text/plain"}, "SELECT 1", 415, "unsupported-query-type"},
			{jsonCT, `{"sql": `, 400, "bad-request"},
			{jsonCT, `{"sql": "SELECT 1", "nope": 1}`, 422, "invalid-query"},
			{jsonCT, `{"sql": "SELECT 1", "max_rows": 0.5}`, 422, "invalid-query"},
			{jsonCT, `{"sql": ""}`, 422, "invalid-query"},
			{jsonCT, `{"sql": "SELECT ?", "params": [[1]]}`, 422, "invalid-query"},
			{sqlCT, "SELEC 1", 422, "sql-rejected"},
			{sqlCT, "SELECT * FROM nope", 422, "sql-error"},
		}
		for _, c := range cases {
			resp, body := e.do(t, s3g.MethodQuery, "/v1/query", c.hdr, c.body)
			wantStatus(t, resp, body, c.code)
			if got := problemType(t, body); got != c.kind {
				t.Errorf("%q: problem %s, want %s", c.body, got, c.kind)
			}
			if resp.Header.Get("Content-Type") != s3g.MediaProblem {
				t.Errorf("content type %q", resp.Header.Get("Content-Type"))
			}
			if c.code == 415 && resp.Header.Get("Accept-Query") == "" {
				t.Error("415 without Accept-Query")
			}
		}
	})

	t.Run("query is cacheable and has a GET equivalent", func(t *testing.T) {
		q := "SELECT section, COUNT(*) AS n FROM posts GROUP BY section ORDER BY section"
		resp, body := e.do(t, s3g.MethodQuery, "/v1/query", sqlCT, q)
		wantStatus(t, resp, body, 200)
		loc := resp.Header.Get("Content-Location")
		if loc == "" || loc != resp.Header.Get("Location") {
			t.Fatalf("Content-Location %q Location %q", loc, resp.Header.Get("Location"))
		}
		etag := resp.Header.Get("ETag")
		resp2, body2 := e.do(t, "GET", loc, nil, "")
		wantStatus(t, resp2, body2, 200)
		if resp2.Header.Get("ETag") != etag {
			t.Fatalf("GET equivalent ETag %q, QUERY %q", resp2.Header.Get("ETag"), etag)
		}
		var a, b s3g.QueryResult
		json.Unmarshal(body, &a)
		json.Unmarshal(body2, &b)
		if fmt.Sprint(a.Rows) != fmt.Sprint(b.Rows) {
			t.Fatal("GET equivalent returned different rows")
		}
		resp, body = e.do(t, s3g.MethodQuery, "/v1/query", map[string]string{"Content-Type": s3g.MediaSQL, "If-None-Match": etag}, q)
		wantStatus(t, resp, body, 304)
		resp, body = e.do(t, "GET", loc, map[string]string{"If-None-Match": `W/` + etag}, "")
		wantStatus(t, resp, body, 304)
		if !strings.Contains(resp.Header.Get("Cache-Control"), "max-age") {
			t.Fatalf("Cache-Control %q", resp.Header.Get("Cache-Control"))
		}
		// A long query has no GET equivalent.
		long := "SELECT 1 AS x" + strings.Repeat(" ", 3000)
		resp, body = e.do(t, s3g.MethodQuery, "/v1/query", sqlCT, long)
		wantStatus(t, resp, body, 200)
		if resp.Header.Get("Content-Location") != "" {
			t.Fatal("Content-Location on a query too long for a URL")
		}
	})

	t.Run("formats", func(t *testing.T) {
		q := "/v1/query?sql=" + url.QueryEscape("SELECT slug, word_count FROM posts WHERE slug IN ('post-00', 'post-03') AND section = 'posts' ORDER BY slug")
		resp, body := e.do(t, "GET", q, map[string]string{"Accept": "text/csv"}, "")
		wantStatus(t, resp, body, 200)
		if string(body) != "slug,word_count\npost-00,6\npost-03,6\n" {
			t.Fatalf("csv %q", body)
		}
		resp, body = e.do(t, "GET", q+"&format=ndjson", nil, "")
		wantStatus(t, resp, body, 200)
		if string(body) != "{\"slug\":\"post-00\",\"word_count\":6}\n{\"slug\":\"post-03\",\"word_count\":6}\n" {
			t.Fatalf("ndjson %q", body)
		}
		resp, body = e.do(t, s3g.MethodQuery, "/v1/query", jsonCT, `{"sql": "SELECT 1 AS a", "format": "csv"}`)
		wantStatus(t, resp, body, 200)
		if string(body) != "a\n1\n" || !strings.Contains(resp.Header.Get("Content-Location"), "format=csv") {
			t.Fatalf("csv via body: %q %q", body, resp.Header.Get("Content-Location"))
		}
		resp, body = e.do(t, "GET", q, map[string]string{"Accept": "image/png"}, "")
		wantStatus(t, resp, body, 406)
		resp, body = e.do(t, "GET", q+"&format=xml", nil, "")
		wantStatus(t, resp, body, 400)
	})

	t.Run("options and cors", func(t *testing.T) {
		resp, body := e.do(t, http.MethodOptions, "/v1/query", map[string]string{
			"Origin": "https://example.com", "Access-Control-Request-Method": "QUERY",
			"Access-Control-Request-Headers": "content-type"}, "")
		wantStatus(t, resp, body, 204)
		h := resp.Header
		if !strings.Contains(h.Get("Allow"), "QUERY") || !strings.Contains(h.Get("Access-Control-Allow-Methods"), "QUERY") ||
			h.Get("Access-Control-Allow-Origin") != "*" || h.Get("Accept-Query") == "" ||
			!strings.Contains(h.Get("Access-Control-Allow-Headers"), "Content-Type") {
			t.Fatalf("headers %v", h)
		}
		for _, p := range []string{"/v1/posts", "/v1/render"} {
			resp, body := e.do(t, http.MethodOptions, p, nil, "")
			wantStatus(t, resp, body, 204)
		}
		resp, body = e.do(t, http.MethodOptions, "/v1/stats", nil, "")
		wantStatus(t, resp, body, 204)
		if resp.Header.Get("Allow") != "GET, HEAD, OPTIONS" || resp.Header.Get("Accept-Query") != "" {
			t.Fatalf("stats Allow %q Accept-Query %q", resp.Header.Get("Allow"), resp.Header.Get("Accept-Query"))
		}
		resp, body = e.do(t, "DELETE", "/v1/posts", nil, "")
		wantStatus(t, resp, body, 405)
		if !strings.Contains(resp.Header.Get("Allow"), "QUERY") {
			t.Fatalf("405 Allow %q", resp.Header.Get("Allow"))
		}
		resp, body = e.do(t, s3g.MethodQuery, "/v1/stats", jsonCT, "{}")
		wantStatus(t, resp, body, 405)
		resp, body = e.do(t, "GET", "/v2/nothing", nil, "")
		wantStatus(t, resp, body, 404)
		if resp.Header.Get("Access-Control-Allow-Origin") != "*" {
			t.Fatal("no CORS header on errors")
		}
	})

	t.Run("posts pagination", func(t *testing.T) {
		seen := map[string]bool{}
		var dates []string
		next := "/v1/posts?limit=7&fields=key,date"
		pages := 0
		for next != "" {
			resp, body := e.do(t, "GET", next, nil, "")
			wantStatus(t, resp, body, 200)
			var l s3g.PostList
			json.Unmarshal(body, &l)
			if l.Total != 46 {
				t.Fatalf("total %d", l.Total)
			}
			posts, _ := l.Posts()
			for _, p := range posts {
				if seen[p.Key] {
					t.Fatalf("duplicate %s across pages", p.Key)
				}
				seen[p.Key] = true
				dates = append(dates, *p.Date)
				if p.Title != nil {
					t.Fatal("title returned though not selected")
				}
			}
			next = ""
			if link := resp.Header.Get("Link"); link != "" {
				next = strings.TrimSuffix(strings.TrimPrefix(strings.Split(link, ";")[0], "<"), ">")
				if l.NextCursor == nil || !strings.Contains(next, url.QueryEscape(*l.NextCursor)) {
					t.Fatalf("Link %q vs next_cursor %v", link, l.NextCursor)
				}
			} else if l.NextCursor != nil {
				t.Fatal("next_cursor without Link")
			}
			pages++
		}
		if len(seen) != 46 || pages != 7 {
			t.Fatalf("saw %d posts in %d pages", len(seen), pages)
		}
		for i := 1; i < len(dates); i++ {
			if dates[i] > dates[i-1] {
				t.Fatalf("not sorted by -date at %d: %s > %s", i, dates[i], dates[i-1])
			}
		}
		// Title sort, both directions, through QUERY.
		for _, sortBy := range []string{"title", "-title", "date"} {
			var keys []string
			cursor := ""
			for {
				body := fmt.Sprintf(`{"sort": %q, "limit": 10, "fields": ["title"], "cursor": %q}`, sortBy, cursor)
				resp, b := e.do(t, s3g.MethodQuery, "/v1/posts", jsonCT, body)
				wantStatus(t, resp, b, 200)
				var l s3g.PostList
				json.Unmarshal(b, &l)
				posts, _ := l.Posts()
				for _, p := range posts {
					keys = append(keys, strings.ToLower(*p.Title))
				}
				if l.NextCursor == nil {
					break
				}
				cursor = *l.NextCursor
			}
			if len(keys) != 46 {
				t.Fatalf("%s: %d posts", sortBy, len(keys))
			}
		}
		resp, body := e.do(t, "GET", "/v1/posts?limit=5&section=til", nil, "")
		var l s3g.PostList
		json.Unmarshal(body, &l)
		resp, body = e.do(t, "GET", "/v1/posts?limit=5&section=links&cursor="+url.QueryEscape(*l.NextCursor), nil, "")
		wantStatus(t, resp, body, 400)
		resp, body = e.do(t, "GET", "/v1/posts?cursor=garbage", nil, "")
		wantStatus(t, resp, body, 400)
		resp, body = e.do(t, "GET", "/v1/posts?limit=500&sort=sideways&since=2024&fields=nope", nil, "")
		wantStatus(t, resp, body, 400)
		var p s3g.Problem
		json.Unmarshal(body, &p)
		if len(p.Errors) != 4 {
			t.Fatalf("errors %+v", p.Errors)
		}
	})

	t.Run("posts filters", func(t *testing.T) {
		count := func(target string) int {
			t.Helper()
			resp, body := e.do(t, "GET", target, nil, "")
			wantStatus(t, resp, body, 200)
			var l s3g.PostList
			json.Unmarshal(body, &l)
			return l.Total
		}
		query := func(body string) (*http.Response, s3g.PostList) {
			t.Helper()
			resp, b := e.do(t, s3g.MethodQuery, "/v1/posts", jsonCT, body)
			wantStatus(t, resp, b, 200)
			var l s3g.PostList
			json.Unmarshal(b, &l)
			return resp, l
		}
		if n := count("/v1/posts?section=til"); n != 15 {
			t.Errorf("section=til: %d", n)
		}
		if n := count("/v1/posts?section=til&section=links"); n != 30 {
			t.Errorf("two sections: %d", n)
		}
		if n := count("/v1/posts?section=til,links"); n != 30 {
			t.Errorf("comma sections: %d", n)
		}
		if n := count("/v1/posts?tag=go"); n != 23 {
			t.Errorf("tag=go: %d", n)
		}
		if n := count("/v1/posts?tag=go&tag=sql"); n != 27 {
			t.Errorf("tag any go,sql: %d", n)
		}
		if n := count("/v1/posts?since=2024-01-01&until=2024-12-31"); n != 15 {
			t.Errorf("2024: %d", n)
		}
		resp, l := query(`{"tags": {"all": ["go", "sql"]}}`)
		if l.Total != 5 {
			t.Errorf("tags.all: %d", l.Total)
		}
		if resp.Header.Get("Content-Location") != "" {
			t.Error("tags.all has no GET equivalent, but Content-Location is set")
		}
		resp, l = query(`{"sections": ["posts"], "tags": {"any": ["sql"]}, "since": "2023-01-01"}`)
		loc := resp.Header.Get("Content-Location")
		if loc == "" || count(loc) != l.Total {
			t.Errorf("Content-Location %q for total %d", loc, l.Total)
		}
		_, l = query(`{"q": "sqlite", "fields": ["key", "snippet", "rank"]}`)
		posts, _ := l.Posts()
		if l.Total != 1 || posts[0].Key != "links/post-07" || !strings.Contains(posts[0].Snippet, "<mark>SQLite</mark>") || posts[0].Rank <= 0 {
			t.Errorf("search: %+v", posts)
		}
		if n := count("/v1/posts?q=quer*"); n != 1 {
			t.Errorf("prefix search: %d", n)
		}
		if n := count("/v1/posts?q=" + url.QueryEscape(`"unbalanced`)); n != 0 {
			t.Errorf("quote in q: %d", n)
		}
		_, l = query(`{"fields": ["key", "body_md", "body_html"], "limit": 1}`)
		posts, _ = l.Posts()
		if posts[0].BodyMD == "" || !strings.Contains(posts[0].BodyHTML, "<strong>text</strong>") {
			t.Errorf("body fields: %+v", posts[0])
		}
		for _, bad := range []string{`{"sort": "relevance"}`, `{"fields": ["snippet"]}`, `{"tags": {"some": ["x"]}}`, `{"limit": 0.5}`} {
			resp, b := e.do(t, s3g.MethodQuery, "/v1/posts", jsonCT, bad)
			wantStatus(t, resp, b, 422)
		}
		resp, b := e.do(t, s3g.MethodQuery, "/v1/posts", map[string]string{"Content-Type": s3g.MediaSQL}, "SELECT 1")
		wantStatus(t, resp, b, 415)
	})

	t.Run("post", func(t *testing.T) {
		resp, body := e.do(t, "GET", "/v1/posts/links/post-07", nil, "")
		wantStatus(t, resp, body, 200)
		var p s3g.Post
		json.Unmarshal(body, &p)
		if p.Key != "links/post-07" || *p.URL != "https://example.com/links/post-07" || p.BodyHTML == "" {
			t.Fatalf("post %+v", p)
		}
		resp, body = e.do(t, "GET", "/v1/posts/links/post-07", map[string]string{"Accept": "text/markdown"}, "")
		wantStatus(t, resp, body, 200)
		if string(body) != "All about SQLite full text search and queries." {
			t.Fatalf("markdown %q", body)
		}
		resp, body = e.do(t, "GET", "/v1/posts/links/post-07", map[string]string{"Accept": "text/html"}, "")
		if string(body) != "<p>All about SQLite full text search and queries.</p>\n" {
			t.Fatalf("html %q", body)
		}
		resp, body = e.do(t, "GET", "/v1/posts/post-07", nil, "")
		wantStatus(t, resp, body, 200)
		if resp.Header.Get("Content-Location") != "/v1/posts/links/post-07" {
			t.Fatalf("Content-Location %q", resp.Header.Get("Content-Location"))
		}
		resp, body = e.do(t, "GET", "/v1/posts/post-01", nil, "")
		wantStatus(t, resp, body, 300)
		var c s3g.Candidates
		json.Unmarshal(body, &c)
		if len(c.Candidates) != 2 || c.Candidates[0].Href != "/v1/posts/links/post-01" {
			t.Fatalf("candidates %+v", c)
		}
		resp, body = e.do(t, "GET", "/v1/posts/nope", nil, "")
		wantStatus(t, resp, body, 404)
		resp, body = e.do(t, "GET", "/v1/posts/links/nope", nil, "")
		wantStatus(t, resp, body, 404)
		resp, body = e.do(t, "GET", "/v1/posts/links/post-07", map[string]string{"Accept": "application/pdf"}, "")
		wantStatus(t, resp, body, 406)
	})

	t.Run("collections", func(t *testing.T) {
		resp, body := e.do(t, "GET", "/v1/tags", nil, "")
		wantStatus(t, resp, body, 200)
		if !strings.HasPrefix(string(body), `{"items":[{"tag":"go","posts":23},{"tag":"sql","posts":9}]`) {
			t.Fatalf("tags %s", body)
		}
		resp, body = e.do(t, "GET", "/v1/sections", nil, "")
		wantStatus(t, resp, body, 200)
		resp, body = e.do(t, "GET", "/v1/stats", nil, "")
		wantStatus(t, resp, body, 200)
		var st s3g.Stats
		json.Unmarshal(body, &st)
		if st.Posts != 46 || st.Sections != 3 || len(st.ByYear) != 4 || st.Database.ETag != e.db.ETag {
			t.Fatalf("stats %+v", st)
		}
		resp, body = e.do(t, "GET", "/v1/schema", nil, "")
		wantStatus(t, resp, body, 200)
		var sc s3g.Schema
		json.Unmarshal(body, &sc)
		names := []string{}
		for _, tb := range sc.Tables {
			names = append(names, tb.Name+":"+tb.Type)
		}
		if strings.Join(names, " ") != "meta:table post_tags:table posts:table posts_fts:virtual tags:table sections:view tag_counts:view" {
			t.Fatalf("tables %v", names)
		}
		resp, body = e.do(t, "GET", "/v1/openapi.json", nil, "")
		wantStatus(t, resp, body, 200)
		resp, body = e.do(t, "HEAD", "/v1/stats", nil, "")
		wantStatus(t, resp, body, 200)
		if len(body) != 0 || resp.Header.Get("ETag") == "" {
			t.Fatal("HEAD returned a body or no ETag")
		}
	})

	t.Run("render", func(t *testing.T) {
		sqlText := "SELECT slug, section FROM posts WHERE section = 'links' ORDER BY slug LIMIT 2"
		resp, body := e.do(t, "GET", "/v1/render?title=Links&sql="+url.QueryEscape(sqlText), nil, "")
		wantStatus(t, resp, body, 200)
		page := string(body)
		if !strings.Contains(page, "<title>Links</title>") || !strings.Contains(page, "<h1>Post 01</h1>") ||
			!strings.Contains(page, "<strong>text</strong>") {
			t.Fatalf("page %s", page)
		}
		link := resp.Header.Get("Link")
		if !strings.HasPrefix(link, "<"+render.DefaultShareBase+"#payload=") {
			t.Fatalf("Link %q", link)
		}
		resp, body = e.do(t, s3g.MethodQuery, "/v1/render", map[string]string{"Content-Type": s3g.MediaJSON, "Accept": s3g.MediaJSON},
			`{"sql": "SELECT slug, section FROM posts WHERE section = 'links' ORDER BY slug LIMIT 2", "vars": {"title": "Links"}}`)
		wantStatus(t, resp, body, 200)
		var rr s3g.RenderResult
		json.Unmarshal(body, &rr)
		if rr.ShareURL == "" || "<"+rr.ShareURL+`>; rel="alternate"; type="text/html"` != link {
			t.Fatalf("share url %q vs link %q", rr.ShareURL, link)
		}
		if len(rr.Payload.Columns) != 6 || rr.Payload.Version != 1 {
			t.Fatalf("payload not hydrated: %v", rr.Payload.Columns)
		}
		if loc := resp.Header.Get("Content-Location"); !strings.HasPrefix(loc, "/v1/render?") {
			t.Fatalf("Content-Location %q", loc)
		}
		resp, body = e.do(t, s3g.MethodQuery, "/v1/render", jsonCT,
			`{"sql": "SELECT '<b>x</b>' AS title, '**hi**' AS body_md", "mode": "post", "templates": {"layout": "<main>{{ body }}</main>", "post": "<h2>{{title}}</h2>{{content}}"}}`)
		wantStatus(t, resp, body, 200)
		if string(body) != "<main><h2>&lt;b&gt;x&lt;/b&gt;</h2><p><strong>hi</strong></p>\n</main>" {
			t.Fatalf("custom templates %q", body)
		}
		if resp.Header.Get("Content-Location") != "" {
			t.Fatal("custom templates have no GET equivalent")
		}
		resp, body = e.do(t, s3g.MethodQuery, "/v1/render", jsonCT, `{"sql": "DELETE FROM posts"}`)
		wantStatus(t, resp, body, 422)
		resp, body = e.do(t, s3g.MethodQuery, "/v1/render", jsonCT, `{"sql": "SELECT 1", "mode": "grid"}`)
		wantStatus(t, resp, body, 422)
		resp, body = e.do(t, "GET", "/v1/render", nil, "")
		wantStatus(t, resp, body, 400)
		resp, body = e.do(t, "GET", "/v1/render?sql=SELECT+1", map[string]string{"Accept": "text/csv"}, "")
		wantStatus(t, resp, body, 406)
		resp, body = e.do(t, s3g.MethodQuery, "/v1/render", map[string]string{"Content-Type": "text/plain"}, "x")
		wantStatus(t, resp, body, 415)
	})

	t.Run("db download", func(t *testing.T) {
		resp, body := e.do(t, "GET", "/v1/db", nil, "")
		wantStatus(t, resp, body, 200)
		if resp.Header.Get("ETag") != e.db.ETag || int64(len(body)) != e.db.Size || string(body[:15]) != "SQLite format 3" {
			t.Fatalf("db etag %q size %d", resp.Header.Get("ETag"), len(body))
		}
		resp, body = e.do(t, "GET", "/v1/db", map[string]string{"If-None-Match": e.db.ETag}, "")
		wantStatus(t, resp, body, 304)
		resp, body = e.do(t, "GET", "/v1/db", map[string]string{"Range": "bytes=0-15"}, "")
		wantStatus(t, resp, body, 206)
		resp, body = e.do(t, "HEAD", "/v1/db", nil, "")
		wantStatus(t, resp, body, 200)
	})

	t.Run("legacy api/query", func(t *testing.T) {
		resp, body := e.do(t, "GET", "/api/query?sql="+url.QueryEscape("SELECT ? AS x")+"&args=%5B5%5D", nil, "")
		wantStatus(t, resp, body, 200)
		if string(body) != "{\"columns\":[\"x\"],\"rows\":[[5]]}\n" || resp.Header.Get("Deprecation") != "true" {
			t.Fatalf("legacy get %q", body)
		}
		resp, body = e.do(t, "POST", "/api/query", jsonCT, `{"sql": "DELETE FROM posts"}`)
		wantStatus(t, resp, body, 400)
		resp, body = e.do(t, "POST", "/api/query", jsonCT, `{"sql": "SELECT 1 AS one"}`)
		wantStatus(t, resp, body, 200)
	})

	// Every operation in the spec was exercised.
	for path, item := range e.spec.doc["paths"].(map[string]any) {
		for method := range item.(map[string]any) {
			found := false
			for k := range e.spec.seen {
				if strings.HasPrefix(k, strings.ToUpper(method)+" "+path+" ") {
					found = true
				}
			}
			if !found {
				t.Errorf("spec operation %s %s not exercised", strings.ToUpper(method), path)
			}
		}
	}
}
