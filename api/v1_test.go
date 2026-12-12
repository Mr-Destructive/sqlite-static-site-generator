package handler

import (
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestHandlerRewrittenPath(t *testing.T) {
	dir := t.TempDir()
	posts := filepath.Join(dir, "posts.json")
	os.WriteFile(posts, []byte(`[{"slug":"a b","section":"posts","path":"posts/a b.md","title":"A","date":"2025-01-01","tags":[],"meta":{},"body_md":"hi"}]`), 0o644)
	t.Setenv("S3G_POSTS", posts)
	t.Setenv("TMPDIR", dir)

	// As Vercel may deliver it: function path plus the original in s3g_path.
	r := httptest.NewRequest("GET", "/api/v1.go?s3g_path=v1/posts/posts/a%2520b&x=1", nil)
	r.Header.Set("Accept", "text/markdown")
	w := httptest.NewRecorder()
	Handler(w, r)
	if w.Code != 200 || w.Body.String() != "hi" {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
	// As the original request, unchanged.
	r = httptest.NewRequest("QUERY", "/v1/query", strings.NewReader("SELECT title FROM posts"))
	r.Header.Set("Content-Type", "application/sql")
	w = httptest.NewRecorder()
	Handler(w, r)
	if w.Code != 200 || !strings.Contains(w.Body.String(), `"rows":[["A"]]`) {
		t.Fatalf("%d %s", w.Code, w.Body)
	}
}
