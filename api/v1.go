// Package handler is the Vercel Go function for the s3g API.
//
// Vercel bundles data/posts.json with the function (see vercel.json). On a
// cold start the function builds the same database file that the Pages
// workflow publishes, in /tmp, and serves it read-only.
package handler

import (
	"context"
	"errors"
	"log"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/api"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
)

var (
	once    sync.Once
	srv     http.Handler
	initErr error
)

func findPosts() (string, error) {
	cands := []string{os.Getenv("S3G_POSTS"), "data/posts.json", "../data/posts.json"}
	if exe, err := os.Executable(); err == nil {
		cands = append(cands, filepath.Join(filepath.Dir(exe), "data/posts.json"))
	}
	for _, c := range cands {
		if c == "" {
			continue
		}
		if _, err := os.Stat(c); err == nil {
			return c, nil
		}
	}
	return "", errors.New("data/posts.json not found in the function bundle")
}

func setup() {
	start := time.Now()
	posts, err := findPosts()
	if err != nil {
		initErr = err
		return
	}
	db, err := blogdb.OpenFromPosts(context.Background(), posts, os.TempDir())
	if err != nil {
		initErr = err
		return
	}
	srv, initErr = api.New(db, api.Options{ShareBase: os.Getenv("S3G_SHARE_BASE")})
	log.Printf("s3g: database ready in %s (%d bytes)", time.Since(start).Round(time.Millisecond), db.Size)
}

// Handler serves every API route. vercel.json routes /v1/*, /api/query
// and /data/s3g.db here, and passes the original path in s3g_path in case
// the platform rewrites r.URL.Path to the function's own path.
func Handler(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	if p := q.Get("s3g_path"); p != "" {
		// p is the escaped path as matched by the route.
		if u, err := url.Parse("/" + p); err == nil {
			q.Del("s3g_path")
			r.URL.Path, r.URL.RawPath, r.URL.RawQuery = u.Path, u.RawPath, q.Encode()
		}
	}
	once.Do(setup)
	if initErr != nil {
		w.Header().Set("Content-Type", "application/problem+json")
		w.WriteHeader(http.StatusServiceUnavailable)
		w.Write([]byte(`{"type":"https://s3g.meetgor.com/API.md#unavailable","title":"Database unavailable","status":503}` + "\n"))
		log.Printf("s3g: init: %v", initErr)
		return
	}
	srv.ServeHTTP(w, r)
}
