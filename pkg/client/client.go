// Package client is a typed Go client for the s3g API.
//
// The same client works offline: NewLocal serves requests from an
// in-process api.Server over a local database file, with no network.
package client

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

// DefaultURL is the public API.
const DefaultURL = "https://sqlite-static-site-generator.vercel.app"

// Client calls the API at BaseURL.
type Client struct {
	BaseURL   string
	HTTP      *http.Client
	UserAgent string
}

// New returns a client for the API at baseURL.
func New(baseURL string) *Client {
	return &Client{BaseURL: strings.TrimRight(baseURL, "/"), HTTP: http.DefaultClient, UserAgent: "s3g-go-client"}
}

// NewLocal returns a client that sends requests straight to h, in process.
func NewLocal(h http.Handler) *Client {
	c := New("http://local.s3g")
	c.HTTP = &http.Client{Transport: handlerTransport{h}}
	return c
}

type handlerTransport struct{ h http.Handler }

func (t handlerTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	rec := httptest.NewRecorder()
	t.h.ServeHTTP(rec, r)
	resp := rec.Result()
	resp.Request = r
	return resp, nil
}

// Error is a failed API call. Problem is set when the server sent RFC
// 9457 problem details.
type Error struct {
	Status  int
	Problem *s3g.Problem
	Body    string
}

func (e *Error) Error() string {
	if e.Problem != nil {
		return e.Problem.Error()
	}
	return fmt.Sprintf("HTTP %d: %s", e.Status, strings.TrimSpace(e.Body))
}

// AmbiguousError is returned by Post for a bare slug that several
// sections use.
type AmbiguousError struct {
	Slug       string
	Candidates []s3g.Candidate
}

func (e *AmbiguousError) Error() string {
	keys := make([]string, len(e.Candidates))
	for i, c := range e.Candidates {
		keys[i] = c.Key
	}
	return fmt.Sprintf("slug %q is in several sections: %s", e.Slug, strings.Join(keys, ", "))
}

// StatusOf returns the HTTP status of an API error, or 0.
func StatusOf(err error) int {
	var e *Error
	if errors.As(err, &e) {
		return e.Status
	}
	var a *AmbiguousError
	if errors.As(err, &a) {
		return http.StatusMultipleChoices
	}
	return 0
}

// NewRequest builds a request for path (with query) relative to BaseURL.
func (c *Client) NewRequest(ctx context.Context, method, path string, body io.Reader) (*http.Request, error) {
	req, err := http.NewRequestWithContext(ctx, method, c.BaseURL+path, body)
	if err != nil {
		return nil, err
	}
	if c.UserAgent != "" {
		req.Header.Set("User-Agent", c.UserAgent)
	}
	return req, nil
}

// NewQueryRequest builds an HTTP QUERY request (RFC 10008). QUERY is safe
// and idempotent; the body carries the query and needs a Content-Type.
func (c *Client) NewQueryRequest(ctx context.Context, path, contentType string, body []byte) (*http.Request, error) {
	req, err := c.NewRequest(ctx, s3g.MethodQuery, path, bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", contentType)
	return req, nil
}

// Do sends req and returns the response if its status is 2xx, 300 or 304.
// Otherwise it returns an *Error.
func (c *Client) Do(req *http.Request) (*http.Response, error) {
	resp, err := c.HTTP.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode < 300 || resp.StatusCode == http.StatusMultipleChoices || resp.StatusCode == http.StatusNotModified {
		return resp, nil
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(io.LimitReader(resp.Body, 1<<20))
	e := &Error{Status: resp.StatusCode, Body: string(b)}
	if strings.HasPrefix(resp.Header.Get("Content-Type"), s3g.MediaProblem) {
		var p s3g.Problem
		if json.Unmarshal(b, &p) == nil {
			e.Problem = &p
		}
	}
	return nil, e
}

func (c *Client) doJSON(req *http.Request, out any) error {
	req.Header.Set("Accept", s3g.MediaJSON)
	resp, err := c.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	dec := json.NewDecoder(resp.Body)
	dec.UseNumber() // keep integers exact in query rows
	return dec.Decode(out)
}

func (c *Client) getJSON(ctx context.Context, path string, out any) error {
	req, err := c.NewRequest(ctx, http.MethodGet, path, nil)
	if err != nil {
		return err
	}
	return c.doJSON(req, out)
}

func (c *Client) queryJSON(ctx context.Context, path string, in, out any) error {
	b, err := json.Marshal(in)
	if err != nil {
		return err
	}
	req, err := c.NewQueryRequest(ctx, path, s3g.MediaJSON, b)
	if err != nil {
		return err
	}
	return c.doJSON(req, out)
}

// Schema returns the tables, views and columns.
func (c *Client) Schema(ctx context.Context) (*s3g.Schema, error) {
	var s s3g.Schema
	return &s, c.getJSON(ctx, "/v1/schema", &s)
}

// Stats returns counts and database facts.
func (c *Client) Stats(ctx context.Context) (*s3g.Stats, error) {
	var s s3g.Stats
	return &s, c.getJSON(ctx, "/v1/stats", &s)
}

// Tags returns tags with post counts.
func (c *Client) Tags(ctx context.Context) ([]s3g.TagCount, error) {
	var out struct{ Items []s3g.TagCount }
	return out.Items, c.getJSON(ctx, "/v1/tags", &out)
}

// Sections returns sections with post counts.
func (c *Client) Sections(ctx context.Context) ([]s3g.Section, error) {
	var out struct{ Items []s3g.Section }
	return out.Items, c.getJSON(ctx, "/v1/sections", &out)
}

// Query runs SQL with QUERY /v1/query and returns the JSON result.
func (c *Client) Query(ctx context.Context, q s3g.QueryRequest) (*s3g.QueryResult, error) {
	q.Format = ""
	var res s3g.QueryResult
	return &res, c.queryJSON(ctx, "/v1/query", q, &res)
}

// QueryStream runs SQL and returns the body in format csv, ndjson or json.
// The caller closes it.
func (c *Client) QueryStream(ctx context.Context, q s3g.QueryRequest, format string) (io.ReadCloser, error) {
	q.Format = format
	b, err := json.Marshal(q)
	if err != nil {
		return nil, err
	}
	req, err := c.NewQueryRequest(ctx, "/v1/query", s3g.MediaJSON, b)
	if err != nil {
		return nil, err
	}
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// PostsQuery returns the GET query string for f, or ok=false if f needs
// QUERY (tags.all).
func PostsQuery(f s3g.PostFilter) (url.Values, bool) {
	if f.Tags != nil && len(f.Tags.All) > 0 {
		return nil, false
	}
	v := url.Values{}
	for _, s := range f.Sections {
		v.Add("section", s)
	}
	if f.Tags != nil {
		for _, t := range f.Tags.Any {
			v.Add("tag", t)
		}
	}
	for k, val := range map[string]string{"since": f.Since, "until": f.Until, "q": f.Q, "sort": f.Sort, "cursor": f.Cursor, "fields": strings.Join(f.Fields, ",")} {
		if val != "" {
			v.Set(k, val)
		}
	}
	if f.Limit != 0 {
		v.Set("limit", strconv.Itoa(f.Limit))
	}
	return v, true
}

// Posts returns one page of posts. It uses GET when the filter fits in a
// URL, since GET responses are cached more widely, and QUERY otherwise.
func (c *Client) Posts(ctx context.Context, f s3g.PostFilter) (*s3g.PostList, error) {
	var l s3g.PostList
	if v, ok := PostsQuery(f); ok {
		return &l, c.getJSON(ctx, "/v1/posts?"+v.Encode(), &l)
	}
	return &l, c.queryJSON(ctx, "/v1/posts", f, &l)
}

// AllPosts follows cursors and returns every matching post.
func (c *Client) AllPosts(ctx context.Context, f s3g.PostFilter) ([]s3g.Post, error) {
	var all []s3g.Post
	for {
		l, err := c.Posts(ctx, f)
		if err != nil {
			return nil, err
		}
		page, err := l.Posts()
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if l.NextCursor == nil {
			return all, nil
		}
		f.Cursor = *l.NextCursor
	}
}

func postPath(key string) string {
	parts := strings.SplitN(strings.Trim(key, "/"), "/", 2)
	for i := range parts {
		parts[i] = url.PathEscape(parts[i])
	}
	return "/v1/posts/" + strings.Join(parts, "/")
}

func (c *Client) getPost(ctx context.Context, key, accept string) (*http.Response, error) {
	req, err := c.NewRequest(ctx, http.MethodGet, postPath(key), nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", accept)
	resp, err := c.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusMultipleChoices {
		defer resp.Body.Close()
		var cands s3g.Candidates
		json.NewDecoder(resp.Body).Decode(&cands)
		return nil, &AmbiguousError{Slug: key, Candidates: cands.Candidates}
	}
	return resp, nil
}

// Post returns one post by "section/slug" or by a bare slug.
func (c *Client) Post(ctx context.Context, key string) (*s3g.Post, error) {
	resp, err := c.getPost(ctx, key, s3g.MediaJSON)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	var p s3g.Post
	return &p, json.NewDecoder(resp.Body).Decode(&p)
}

// PostBody returns a post as text/markdown or text/html.
func (c *Client) PostBody(ctx context.Context, key, mediaType string) (string, error) {
	resp, err := c.getPost(ctx, key, mediaType)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	return string(b), err
}

// Render renders a query result and returns the page, share link and
// payload.
func (c *Client) Render(ctx context.Context, r s3g.RenderRequest) (*s3g.RenderResult, error) {
	var res s3g.RenderResult
	return &res, c.queryJSON(ctx, "/v1/render", r, &res)
}

// DownloadDB writes the database file to w unless etag is still current.
// It returns the file's ETag and whether it was unchanged.
func (c *Client) DownloadDB(ctx context.Context, w io.Writer, etag string) (string, bool, error) {
	req, err := c.NewRequest(ctx, http.MethodGet, "/v1/db", nil)
	if err != nil {
		return "", false, err
	}
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	resp, err := c.Do(req)
	if err != nil {
		return "", false, err
	}
	defer resp.Body.Close()
	if resp.StatusCode == http.StatusNotModified {
		return etag, true, nil
	}
	if _, err := io.Copy(w, resp.Body); err != nil {
		return "", false, err
	}
	return resp.Header.Get("ETag"), false, nil
}
