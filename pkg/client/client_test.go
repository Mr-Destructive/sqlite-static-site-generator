package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/api"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

const posts = `[
 {"slug":"one","section":"posts","path":"posts/one.md","title":"One","date":"2025-01-01","tags":["go","sql"],"meta":{"link":"https://x/posts/one"},"body_md":"first *post* about sqlite"},
 {"slug":"two","section":"links","path":"links/two.md","title":"Two","date":"2025-02-01","tags":["go"],"meta":{},"body_md":"second"},
 {"slug":"two","section":"til","path":"til/two.md","title":"Two again","date":"2025-03-01","tags":[],"meta":{},"body_md":"third"}
]`

func server(t *testing.T) (http.Handler, *blogdb.DB) {
	t.Helper()
	path := filepath.Join(t.TempDir(), "s3g.db")
	if err := blogdb.Build(context.Background(), []byte(posts), path); err != nil {
		t.Fatal(err)
	}
	db, err := blogdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	s, err := api.New(db, api.Options{})
	if err != nil {
		t.Fatal(err)
	}
	return s, db
}

// methodLog records the methods that reached the server.
type methodLog struct {
	mu sync.Mutex
	m  []string
	h  http.Handler
}

func (l *methodLog) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	l.mu.Lock()
	l.m = append(l.m, r.Method+" "+r.URL.Path)
	l.mu.Unlock()
	l.h.ServeHTTP(w, r)
}

func TestClientOverHTTP(t *testing.T) {
	h, db := server(t)
	log := &methodLog{h: h}
	ts := httptest.NewServer(log) // a real TCP server: QUERY goes over the wire
	defer ts.Close()
	c := New(ts.URL)
	ctx := context.Background()

	res, err := c.Query(ctx, s3g.QueryRequest{SQL: "SELECT title FROM posts WHERE slug = ? ORDER BY title", Params: []any{"two"}})
	if err != nil || res.RowCount != 2 || res.Rows[0][0] != "Two" {
		t.Fatalf("query: %+v %v", res, err)
	}
	if log.m[0] != "QUERY /v1/query" {
		t.Fatalf("method %q", log.m[0])
	}

	_, err = c.Query(ctx, s3g.QueryRequest{SQL: "DELETE FROM posts"})
	var apiErr *Error
	if !errors.As(err, &apiErr) || apiErr.Status != 422 || apiErr.Problem == nil {
		t.Fatalf("rejected query error: %#v", err)
	}

	body, err := c.QueryStream(ctx, s3g.QueryRequest{SQL: "SELECT slug FROM posts WHERE section = 'posts'"}, "csv")
	if err != nil {
		t.Fatal(err)
	}
	var buf bytes.Buffer
	buf.ReadFrom(body)
	body.Close()
	if buf.String() != "slug\none\n" {
		t.Fatalf("csv %q", buf.String())
	}

	log.m = nil
	all, err := c.AllPosts(ctx, s3g.PostFilter{Limit: 1, Fields: []string{"key"}})
	if err != nil || len(all) != 3 {
		t.Fatalf("all posts: %v %v", all, err)
	}
	if log.m[0] != "GET /v1/posts" || len(log.m) != 3 {
		t.Fatalf("simple filter should use GET: %v", log.m)
	}
	log.m = nil
	l, err := c.Posts(ctx, s3g.PostFilter{Tags: &s3g.TagFilter{All: []string{"go", "sql"}}})
	if err != nil || l.Total != 1 || log.m[0] != "QUERY /v1/posts" {
		t.Fatalf("tags.all: %+v %v %v", l, err, log.m)
	}

	p, err := c.Post(ctx, "posts/one")
	if err != nil || *p.Title != "One" || p.BodyHTML != "<p>first <em>post</em> about sqlite</p>\n" {
		t.Fatalf("post: %+v %v", p, err)
	}
	md, err := c.PostBody(ctx, "one", s3g.MediaMarkdown)
	if err != nil || md != "first *post* about sqlite" {
		t.Fatalf("markdown by bare slug: %q %v", md, err)
	}
	_, err = c.Post(ctx, "two")
	var amb *AmbiguousError
	if !errors.As(err, &amb) || len(amb.Candidates) != 2 || StatusOf(err) != 300 {
		t.Fatalf("ambiguous: %v", err)
	}
	_, err = c.Post(ctx, "nope")
	if StatusOf(err) != 404 {
		t.Fatalf("missing: %v", err)
	}

	r, err := c.Render(ctx, s3g.RenderRequest{SQL: "SELECT slug, section FROM posts WHERE section = 'posts'"})
	if err != nil || r.ShareURL == "" || r.Payload.Columns[2] != "title" {
		t.Fatalf("render: %+v %v", r, err)
	}

	var file bytes.Buffer
	etag, same, err := c.DownloadDB(ctx, &file, "")
	if err != nil || same || etag != db.ETag || int64(file.Len()) != db.Size {
		t.Fatalf("download: %q %v %v %d", etag, same, err, file.Len())
	}
	_, same, err = c.DownloadDB(ctx, &file, etag)
	if err != nil || !same {
		t.Fatalf("conditional download: %v %v", same, err)
	}

	tags, _ := c.Tags(ctx)
	secs, _ := c.Sections(ctx)
	st, _ := c.Stats(ctx)
	sc, _ := c.Schema(ctx)
	if len(tags) != 2 || len(secs) != 3 || st.Posts != 3 || len(sc.Tables) == 0 {
		t.Fatalf("tags %v sections %v stats %+v", tags, secs, st)
	}
}

func TestClientLocal(t *testing.T) {
	h, _ := server(t)
	c := NewLocal(h)
	res, err := c.Query(context.Background(), s3g.QueryRequest{SQL: "SELECT COUNT(*) FROM posts"})
	if err != nil || res.Rows[0][0] != json.Number("3") {
		t.Fatalf("local query: %+v %v", res, err)
	}
}
