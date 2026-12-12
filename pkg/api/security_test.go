package api

import (
	"context"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

// A caller controls every byte of a rendered page (html column, templates).
// The page must not be able to run script on the API origin.
func TestRenderedHTMLIsSandboxed(t *testing.T) {
	e := newEnv(t)
	xss := `SELECT '<img src=x onerror=alert(document.domain)>' AS html`
	resp, body := e.do(t, "GET", "/v1/render?sql="+url.QueryEscape(xss), map[string]string{"Accept": "text/html,*/*;q=0.8"}, "")
	wantStatus(t, resp, body, 200)
	if !strings.Contains(string(body), "onerror=") {
		t.Fatalf("expected the raw html column in the page: %s", body)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.HasPrefix(csp, "sandbox") || strings.Contains(csp, "allow-scripts") ||
		strings.Contains(csp, "allow-same-origin") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("render page CSP %q does not sandbox scripts", csp)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("render page without nosniff")
	}

	resp, body = e.do(t, "GET", "/v1/posts/posts/post-00", map[string]string{"Accept": "text/html"}, "")
	wantStatus(t, resp, body, 200)
	if !strings.HasPrefix(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatal("post HTML without sandbox CSP")
	}

	for _, target := range []string{"/v1/query?format=csv&sql=" + url.QueryEscape("SELECT '<script>alert(1)</script>'"), "/nope"} {
		resp, body = e.do(t, "GET", target, nil, "")
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: no nosniff", target)
		}
	}
}

// One short query must not make the server hold or send hundreds of MB.
func TestResultSizeIsBounded(t *testing.T) {
	e := newEnv(t)
	query := func(sql string) (int, []byte, string) {
		t.Helper()
		resp, body := e.do(t, s3g.MethodQuery, "/v1/query", sqlCT, sql)
		return resp.StatusCode, body, resp.Header.Get("S3G-Truncated")
	}
	cols := strings.TrimSuffix(strings.Repeat("randomblob(1000000), ", 20), ", ")
	if code, body, _ := query("SELECT " + cols); code != 422 || problemType(t, body) != "result-too-large" {
		t.Fatalf("20 x 1 MB columns: %d %.200s", code, body)
	}
	if code, body, _ := query("SELECT zeroblob(2000000)"); code != 422 || !strings.Contains(string(body), "too big") {
		t.Fatalf("2 MB value: %d %.200s", code, body)
	}
	if code, body, _ := query("SELECT " + strings.TrimSuffix(strings.Repeat("1, ", 65), ", ")); code != 422 {
		t.Fatalf("65 columns: %d %.200s", code, body)
	}
	// Strings that grow when JSON-escaped count at their escaped size.
	code, body, trunc := query("WITH RECURSIVE c(x) AS (SELECT 1 UNION ALL SELECT x+1 FROM c LIMIT 40) " +
		"SELECT replace(hex(zeroblob(250000)), '0', char(1)) FROM c")
	if code != 200 || trunc != "true" || len(body) > MaxResultBytes+4096 {
		t.Fatalf("many rows: %d truncated=%q, %d bytes", code, trunc, len(body))
	}
}

func TestConcurrentQueriesAreBounded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s3g.db")
	if err := blogdb.Build(context.Background(), fixturePosts(), path); err != nil {
		t.Fatal(err)
	}
	db, err := blogdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	s, err := New(db, Options{Timeout: 300 * time.Millisecond, MaxQueries: 1})
	if err != nil {
		t.Fatal(err)
	}
	srv := httptest.NewServer(s)
	defer srv.Close()
	get := func() (int, string) {
		resp, err := http.Get(srv.URL + "/v1/query?sql=SELECT+1")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode, resp.Header.Get("Retry-After")
	}
	s.slots <- struct{}{} // a query is running
	start := time.Now()
	if code, ra := get(); code != 503 || ra == "" || time.Since(start) < 250*time.Millisecond {
		t.Fatalf("with no free slot: %d Retry-After=%q after %s", code, ra, time.Since(start))
	}
	<-s.slots
	if code, _ := get(); code != 200 {
		t.Fatalf("with a free slot: %d", code)
	}
}

// On serverless hosts the database is bigger than a function response may be,
// so /v1/db redirects to a static copy.
func TestDBRedirect(t *testing.T) {
	path := filepath.Join(t.TempDir(), "s3g.db")
	if err := blogdb.Build(context.Background(), fixturePosts(), path); err != nil {
		t.Fatal(err)
	}
	db, err := blogdb.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	srv, err := New(db, Options{DBRedirect: "https://example.test/data/s3g.db"})
	if err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"/v1/db", "/data/s3g.db"} {
		rec := httptest.NewRecorder()
		srv.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != http.StatusTemporaryRedirect {
			t.Fatalf("%s: status %d, want 307", path, rec.Code)
		}
		if got := rec.Header().Get("Location"); got != "https://example.test/data/s3g.db" {
			t.Fatalf("%s: Location %q", path, got)
		}
	}
}
