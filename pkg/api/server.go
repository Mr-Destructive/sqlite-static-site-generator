// Package api serves the s3g HTTP API over a read-only blogdb.DB.
package api

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/render"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
	"gopkg.in/yaml.v3"
)

// Defaults for Options.
const (
	DefaultTimeout    = 3 * time.Second
	DefaultMaxRows    = 1000
	MaxRowsLimit      = 10000
	MaxResultBytes    = 8 << 20
	MaxBodyBytes      = 64 << 10
	DefaultMaxQueries = 4
	maxGetEquivURL    = 2000
	cacheControl      = "public, max-age=300, s-maxage=3600, stale-while-revalidate=86400"
	problemTypeBase   = "https://s3g.meetgor.com/API.md#"
)

// Options configure a Server.
type Options struct {
	Timeout   time.Duration // per query
	ShareBase string        // render.html URL for share links
	Logger    *log.Logger   // nil: no request log
	// MaxQueries is how many user queries may run at once; more wait
	// for a slot until their timeout, then get 503.
	MaxQueries int
	// DBRedirect, when set, answers GET /v1/db with a 307 to this URL
	// instead of streaming the file. Serverless hosts cap response bodies
	// (Vercel: 4.5 MB) below the database size.
	DBRedirect string
}

// Server is an http.Handler for the API.
type Server struct {
	db      *blogdb.DB
	opt     Options
	openapi []byte
	slots   chan struct{}
}

// New returns a Server reading db.
func New(db *blogdb.DB, opt Options) (*Server, error) {
	if opt.Timeout <= 0 {
		opt.Timeout = DefaultTimeout
	}
	if opt.ShareBase == "" {
		opt.ShareBase = render.DefaultShareBase
	}
	if opt.MaxQueries <= 0 {
		opt.MaxQueries = DefaultMaxQueries
	}
	var doc any
	if err := yaml.Unmarshal(s3g.OpenAPIYAML, &doc); err != nil {
		return nil, fmt.Errorf("openapi.yaml: %w", err)
	}
	js, err := json.Marshal(doc)
	if err != nil {
		return nil, fmt.Errorf("openapi.yaml: %w", err)
	}
	return &Server{db: db, opt: opt, openapi: js, slots: make(chan struct{}, opt.MaxQueries)}, nil
}

// reply is a buffered response. Handlers return one; ServeHTTP adds
// validators, caching and CORS, then writes it.
type reply struct {
	status int
	header http.Header
	body   []byte
	// cacheable marks a 200 derived only from the database and request.
	cacheable bool
}

func newReply(status int, contentType string, body []byte) *reply {
	h := http.Header{}
	if contentType != "" {
		h.Set("Content-Type", contentType)
	}
	return &reply{status: status, header: h, body: body, cacheable: status == http.StatusOK}
}

func jsonReply(status int, v any) *reply {
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		return problem(http.StatusInternalServerError, "internal", "Internal error", err.Error())
	}
	return newReply(status, s3g.MediaJSON, buf.Bytes())
}

// problem returns an RFC 9457 reply.
func problem(status int, kind, title, detail string, errs ...s3g.FieldError) *reply {
	p := s3g.Problem{Type: problemTypeBase + kind, Title: title, Status: status, Detail: detail, Errors: errs}
	b, _ := json.Marshal(p)
	r := newReply(status, s3g.MediaProblem, append(b, '\n'))
	r.cacheable = false
	return r
}

// route describes the methods one path accepts.
type route struct {
	get         func(*http.Request) *reply
	query       func(*http.Request, []byte, string) *reply // body, media type
	post        func(*http.Request, []byte) *reply
	acceptQuery []string // media types for QUERY bodies
	raw         http.HandlerFunc
}

func (rt route) allow() string {
	m := []string{}
	if rt.get != nil || rt.raw != nil {
		m = append(m, "GET", "HEAD")
	}
	if rt.query != nil {
		m = append(m, s3g.MethodQuery)
	}
	if rt.post != nil {
		m = append(m, "POST")
	}
	return strings.Join(append(m, "OPTIONS"), ", ")
}

// splitPath returns the unescaped segments of p.
func splitPath(p string) ([]string, bool) {
	var segs []string
	for _, s := range strings.Split(strings.Trim(p, "/"), "/") {
		u, err := url.PathUnescape(s)
		if err != nil {
			return nil, false
		}
		segs = append(segs, u)
	}
	return segs, true
}

func (s *Server) match(r *http.Request) (route, bool) {
	segs, ok := splitPath(r.URL.EscapedPath())
	if !ok {
		return route{}, false
	}
	path := "/" + strings.Join(segs, "/")
	switch path {
	case "/v1/openapi.json":
		return route{get: s.getOpenAPI}, true
	case "/v1/schema":
		return route{get: s.getSchema}, true
	case "/v1/query":
		return route{get: s.getQuery, query: s.queryQuery, acceptQuery: []string{s3g.MediaSQL, s3g.MediaJSON}}, true
	case "/v1/posts":
		return route{get: s.getPosts, query: s.queryPosts, acceptQuery: []string{s3g.MediaJSON}}, true
	case "/v1/tags":
		return route{get: s.getTags}, true
	case "/v1/sections":
		return route{get: s.getSections}, true
	case "/v1/stats":
		return route{get: s.getStats}, true
	case "/v1/render":
		return route{get: s.getRender, query: s.queryRender, acceptQuery: []string{s3g.MediaJSON}}, true
	case "/v1/db", "/data/s3g.db":
		return route{raw: s.serveDB}, true
	case "/api/query":
		return route{get: s.legacyGet, post: s.legacyPost}, true
	}
	if len(segs) == 3 && segs[0] == "v1" && segs[1] == "posts" {
		slug := segs[2]
		return route{get: func(r *http.Request) *reply { return s.getPostBySlug(r, slug) }}, true
	}
	if len(segs) == 4 && segs[0] == "v1" && segs[1] == "posts" {
		sec, slug := segs[2], segs[3]
		return route{get: func(r *http.Request) *reply { return s.getPost(r, sec, slug) }}, true
	}
	return route{}, false
}

const (
	corsMethods = "GET, HEAD, QUERY, POST, OPTIONS"
	corsHeaders = "Accept, Content-Type, If-None-Match, If-Modified-Since, Range"
	corsExpose  = "ETag, Content-Location, Location, Link, Accept-Query, Allow, S3G-Truncated, Server-Timing, Deprecation"
)

func setCORS(h http.Header) {
	h.Set("Access-Control-Allow-Origin", "*")
	h.Set("Access-Control-Expose-Headers", corsExpose)
	// Every body here can carry caller-chosen bytes; never let a browser
	// sniff one into HTML.
	h.Set("X-Content-Type-Options", "nosniff")
}

// renderCSP is sent with rendered HTML. Pages are built from caller SQL,
// results and templates, so they get a sandbox with no scripts and an
// opaque origin: styles and images load, nothing runs on the API origin.
const renderCSP = "sandbox allow-popups allow-popups-to-escape-sandbox; default-src 'none'; " +
	"style-src 'unsafe-inline' https:; img-src https: data:; font-src https: data:; " +
	"base-uri 'none'; form-action 'none'; frame-ancestors 'none'"

// ServeHTTP routes a request.
func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	rec := &statusWriter{ResponseWriter: w, status: http.StatusOK}
	s.serve(rec, r)
	if s.opt.Logger != nil {
		s.opt.Logger.Printf("%s %s %d %s", r.Method, r.URL.RequestURI(), rec.status, time.Since(start).Round(time.Microsecond))
	}
}

type statusWriter struct {
	http.ResponseWriter
	status int
}

func (w *statusWriter) WriteHeader(code int) {
	w.status = code
	w.ResponseWriter.WriteHeader(code)
}

func (s *Server) serve(w http.ResponseWriter, r *http.Request) {
	setCORS(w.Header())
	rt, ok := s.match(r)
	if !ok {
		s.write(w, r, problem(http.StatusNotFound, "not-found", "Not found", "No resource at "+r.URL.Path+". See /v1/openapi.json."))
		return
	}
	if len(rt.acceptQuery) > 0 {
		w.Header().Set("Accept-Query", acceptQueryValue(rt.acceptQuery))
	}
	switch r.Method {
	case http.MethodOptions:
		h := w.Header()
		h.Set("Allow", rt.allow())
		h.Set("Access-Control-Allow-Methods", corsMethods)
		h.Set("Access-Control-Allow-Headers", corsHeaders)
		h.Set("Access-Control-Max-Age", "86400")
		w.WriteHeader(http.StatusNoContent)
		return
	case http.MethodGet, http.MethodHead:
		if rt.raw != nil {
			rt.raw(w, r)
			return
		}
		if rt.get != nil {
			s.write(w, r, rt.get(r))
			return
		}
	case s3g.MethodQuery:
		if rt.query != nil {
			s.write(w, r, s.handleQuery(r, rt))
			return
		}
	case http.MethodPost:
		if rt.post != nil {
			body, rep := readBody(r)
			if rep == nil {
				rep = rt.post(r, body)
			}
			s.write(w, r, rep)
			return
		}
	}
	w.Header().Set("Allow", rt.allow())
	s.write(w, r, problem(http.StatusMethodNotAllowed, "method-not-allowed", "Method not allowed",
		r.Method+" is not supported here. Allowed: "+rt.allow()+"."))
}

// acceptQueryValue formats an Accept-Query structured field list.
func acceptQueryValue(types []string) string {
	return strings.Join(types, ", ")
}

func readBody(r *http.Request) ([]byte, *reply) {
	body, err := io.ReadAll(io.LimitReader(r.Body, MaxBodyBytes+1))
	if err != nil {
		return nil, problem(http.StatusBadRequest, "bad-request", "Could not read the request body", err.Error())
	}
	if len(body) > MaxBodyBytes {
		return nil, problem(http.StatusRequestEntityTooLarge, "body-too-large", "Request body too large",
			fmt.Sprintf("The limit is %d bytes.", MaxBodyBytes))
	}
	return body, nil
}

// handleQuery applies the RFC 10008 request rules shared by every QUERY
// route, then calls the route.
func (s *Server) handleQuery(r *http.Request, rt route) *reply {
	ct := r.Header.Get("Content-Type")
	if ct == "" {
		return problem(http.StatusBadRequest, "missing-content-type", "Missing Content-Type",
			"A QUERY request must say what its body is. Accepted: "+acceptQueryValue(rt.acceptQuery)+".")
	}
	mt, params, err := mime.ParseMediaType(ct)
	if err != nil {
		return problem(http.StatusBadRequest, "bad-request", "Malformed Content-Type", err.Error())
	}
	supported := false
	for _, t := range rt.acceptQuery {
		if mt == t {
			supported = true
		}
	}
	if !supported {
		return problem(http.StatusUnsupportedMediaType, "unsupported-query-type", "Unsupported query format",
			mt+" is not accepted here. Accepted: "+acceptQueryValue(rt.acceptQuery)+".")
	}
	if cs, ok := params["charset"]; ok && !strings.EqualFold(cs, "utf-8") {
		return problem(http.StatusUnsupportedMediaType, "unsupported-query-type", "Unsupported charset", "Only UTF-8 is accepted.")
	}
	body, rep := readBody(r)
	if rep != nil {
		return rep
	}
	return rt.query(r, body, mt)
}

// write finishes and sends a reply: ETag and 304 for cacheable replies,
// Cache-Control, then the body (none for HEAD).
func (s *Server) write(w http.ResponseWriter, r *http.Request, rep *reply) {
	h := w.Header()
	for k, v := range rep.header {
		h[k] = v
	}
	if rep.cacheable && rep.status == http.StatusOK {
		sum := sha256.New()
		sum.Write([]byte(s.db.ETag))
		sum.Write([]byte(h.Get("Content-Type")))
		sum.Write(rep.body)
		etag := `"` + hex.EncodeToString(sum.Sum(nil))[:32] + `"`
		h.Set("ETag", etag)
		h.Set("Cache-Control", cacheControl)
		if h.Get("Vary") == "" {
			h.Set("Vary", "Accept")
		}
		if etagMatch(r.Header.Get("If-None-Match"), etag) {
			h.Del("Content-Type")
			w.WriteHeader(http.StatusNotModified)
			return
		}
	} else if rep.status >= 400 {
		h.Set("Cache-Control", "no-store")
	}
	h.Set("Content-Length", fmt.Sprint(len(rep.body)))
	w.WriteHeader(rep.status)
	if r.Method != http.MethodHead {
		w.Write(rep.body)
	}
}

// etagMatch implements the weak comparison of If-None-Match.
func etagMatch(header, etag string) bool {
	if header == "" {
		return false
	}
	for _, t := range strings.Split(header, ",") {
		t = strings.TrimSpace(t)
		if t == "*" || strings.TrimPrefix(t, "W/") == etag {
			return true
		}
	}
	return false
}

// negotiate picks the first of offers acceptable under the Accept
// header. The first offer is the default. It returns "" if none fit.
func negotiate(r *http.Request, offers ...string) string {
	accept := r.Header.Get("Accept")
	if accept == "" {
		return offers[0]
	}
	best, bestQ, bestSpec := "", 0.0, -1
	for _, offer := range offers {
		for _, part := range strings.Split(accept, ",") {
			mt, params, err := mime.ParseMediaType(strings.TrimSpace(part))
			if err != nil {
				continue
			}
			q := 1.0
			if v, ok := params["q"]; ok {
				fmt.Sscanf(v, "%g", &q)
			}
			spec := -1
			switch {
			case mt == offer:
				spec = 2
			case strings.HasSuffix(mt, "/*") && strings.HasPrefix(offer, strings.TrimSuffix(mt, "*")):
				spec = 1
			case mt == "*/*":
				spec = 0
			}
			if spec < 0 || q <= 0 {
				continue
			}
			if q > bestQ || q == bestQ && spec > bestSpec {
				best, bestQ, bestSpec = offer, q, spec
			}
		}
	}
	return best
}

func notAcceptable(offers ...string) *reply {
	return problem(http.StatusNotAcceptable, "not-acceptable", "Not acceptable",
		"Available representations: "+strings.Join(offers, ", ")+".")
}

// equivalent sets Content-Location and Location on a QUERY reply when the
// same read is available as GET at path?q, per RFC 10008 sections 2.3-2.4.
func equivalent(rep *reply, path string, q url.Values) {
	if rep.status != http.StatusOK {
		return
	}
	u := path
	if enc := q.Encode(); enc != "" {
		u += "?" + enc
	}
	if len(u) > maxGetEquivURL {
		return
	}
	rep.header.Set("Content-Location", u)
	rep.header.Set("Location", u)
}

var errBadJSON = errors.New("bad json")

// decodeStrict decodes JSON, rejecting unknown fields and trailing data.
func decodeStrict(body []byte, v any) error {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.DisallowUnknownFields()
	dec.UseNumber()
	if err := dec.Decode(v); err != nil {
		return err
	}
	if dec.More() {
		return fmt.Errorf("%w: trailing data after the JSON value", errBadJSON)
	}
	return nil
}

// bodyProblem maps a JSON decode error: syntax errors are 400, valid JSON
// with the wrong shape is 422.
func bodyProblem(err error) *reply {
	var syn *json.SyntaxError
	if errors.As(err, &syn) || errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, errBadJSON) {
		return problem(http.StatusBadRequest, "bad-request", "Malformed JSON body", err.Error())
	}
	return problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid query", err.Error())
}
