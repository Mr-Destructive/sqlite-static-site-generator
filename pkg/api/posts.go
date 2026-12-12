package api

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

const (
	defaultLimit = 20
	maxLimit     = 100
)

var (
	allFields     = []string{"key", "id", "section", "slug", "path", "title", "date", "tags", "url", "description", "word_count", "body_md", "body_html", "snippet", "rank"}
	defaultFields = []string{"key", "section", "slug", "title", "date", "tags", "url", "description", "word_count"}
	sorts         = map[string]bool{"-date": true, "date": true, "title": true, "-title": true, "relevance": true}
	isoDate       = regexp.MustCompile(`^\d{4}-\d{2}-\d{2}$`)
)

// postQuery is a validated PostFilter.
type postQuery struct {
	s3g.PostFilter
	fields map[string]bool
	match  string // FTS5 expression from Q
	cursor *cursor
}

type cursor struct {
	Sort   string `json:"s"`
	Filter string `json:"f"`
	Key    []any  `json:"k,omitempty"`
	Offset int    `json:"o,omitempty"`
}

func encodeCursor(c cursor) string {
	b, _ := json.Marshal(c)
	return base64.RawURLEncoding.EncodeToString(b)
}

// ftsQuery turns plain text into an FTS5 query: every word must match;
// a trailing * makes a word a prefix.
func ftsQuery(q string) string {
	var parts []string
	for _, w := range strings.Fields(q) {
		prefix := strings.HasSuffix(w, "*")
		w = strings.Trim(w, `*"`)
		if w == "" {
			continue
		}
		p := `"` + strings.ReplaceAll(w, `"`, `""`) + `"`
		if prefix {
			p += "*"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, " ")
}

// fingerprint identifies the filter a cursor belongs to.
func (q *postQuery) fingerprint() string {
	f := q.PostFilter
	f.Fields, f.Limit, f.Cursor = nil, 0, ""
	f.Sections = append([]string{}, f.Sections...)
	sort.Strings(f.Sections)
	b, _ := json.Marshal(f)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:6])
}

// validate checks and normalizes a filter.
func validate(f s3g.PostFilter) (*postQuery, []s3g.FieldError) {
	var errs []s3g.FieldError
	bad := func(name, reason string) { errs = append(errs, s3g.FieldError{Name: name, Reason: reason}) }
	q := &postQuery{PostFilter: f, fields: map[string]bool{}}
	if q.Tags != nil && len(q.Tags.Any) == 0 && len(q.Tags.All) == 0 {
		q.Tags = nil
	}
	for _, d := range []struct{ name, v string }{{"since", f.Since}, {"until", f.Until}} {
		if d.v != "" && !isoDate.MatchString(d.v) {
			bad(d.name, "must be a date like 2025-01-31")
		}
	}
	q.Q = strings.TrimSpace(q.Q)
	if q.Q != "" {
		q.match = ftsQuery(q.Q)
		if q.match == "" {
			q.Q = ""
		}
	}
	if q.Sort == "" {
		q.Sort = "-date"
		if q.Q != "" {
			q.Sort = "relevance"
		}
	}
	if !sorts[q.Sort] {
		bad("sort", "must be one of -date, date, title, -title, relevance")
	} else if q.Sort == "relevance" && q.Q == "" {
		bad("sort", "relevance needs q")
	}
	if q.Limit == 0 {
		q.Limit = defaultLimit
	} else if q.Limit < 1 || q.Limit > maxLimit {
		bad("limit", fmt.Sprintf("must be from 1 to %d", maxLimit))
	}
	fields := q.Fields
	if len(fields) == 0 {
		fields = defaultFields
	}
	known := map[string]bool{}
	for _, f := range allFields {
		known[f] = true
	}
	for _, f := range fields {
		switch {
		case !known[f]:
			bad("fields", fmt.Sprintf("unknown field %q", f))
		case (f == "snippet" || f == "rank") && q.Q == "":
			bad("fields", f+" needs q")
		default:
			q.fields[f] = true
		}
	}
	q.fields["key"] = true
	if q.Cursor != "" {
		var c cursor
		b, err := base64.RawURLEncoding.DecodeString(q.Cursor)
		if err == nil {
			err = json.Unmarshal(b, &c)
		}
		switch {
		case err != nil:
			bad("cursor", "is not a cursor from this API")
		case c.Sort != q.Sort || c.Filter != q.fingerprint():
			bad("cursor", "belongs to a different filter or sort")
		default:
			q.cursor = &c
		}
	}
	return q, errs
}

// sortSpec returns the ORDER BY key expression and direction.
func sortSpec(s string) (expr string, desc bool) {
	switch s {
	case "date":
		return "coalesce(p.date, '')", false
	case "title":
		return "lower(coalesce(p.title, ''))", false
	case "-title":
		return "lower(coalesce(p.title, ''))", true
	default:
		return "coalesce(p.date, '')", true
	}
}

const rankExpr = "-bm25(posts_fts, 10.0, 3.0, 1.0)"

// list runs a validated filter.
func (s *Server) list(ctx context.Context, q *postQuery) (*s3g.PostList, error) {
	from := " FROM posts p"
	var where []string
	var args []any
	if q.Q != "" {
		from += " JOIN posts_fts ON posts_fts.rowid = p.id"
		where = append(where, "posts_fts MATCH ?")
		args = append(args, q.match)
	}
	in := func(n int) string { return strings.TrimSuffix(strings.Repeat("?, ", n), ", ") }
	if len(q.Sections) > 0 {
		where = append(where, "p.section IN ("+in(len(q.Sections))+")")
		for _, v := range q.Sections {
			args = append(args, v)
		}
	}
	if q.Since != "" {
		where = append(where, "p.date >= ?")
		args = append(args, q.Since)
	}
	if q.Until != "" {
		where = append(where, "p.date <= ?")
		args = append(args, q.Until)
	}
	const tagSub = "p.id IN (SELECT pt.post_id FROM post_tags pt JOIN tags t ON t.id = pt.tag_id WHERE t.tag "
	if q.Tags != nil {
		if len(q.Tags.Any) > 0 {
			where = append(where, tagSub+"IN ("+in(len(q.Tags.Any))+"))")
			for _, v := range q.Tags.Any {
				args = append(args, v)
			}
		}
		for _, v := range q.Tags.All {
			where = append(where, tagSub+"= ?)")
			args = append(args, v)
		}
	}
	cond := ""
	if len(where) > 0 {
		cond = " WHERE " + strings.Join(where, " AND ")
	}
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	out := &s3g.PostList{Items: []json.RawMessage{}, Limit: q.Limit}
	if err := conn.QueryRowContext(ctx, "SELECT COUNT(*)"+from+cond, args...).Scan(&out.Total); err != nil {
		return nil, matchError(err)
	}

	cols := "p.id, p.section, p.slug, p.path, p.title, p.date, p.tags_json, p.url, p.description, p.word_count, "
	if q.fields["body_md"] || q.fields["body_html"] {
		cols += "p.body_md"
	} else {
		cols += "NULL"
	}
	order, keyExpr := "", ""
	pageArgs := append([]any{}, args...)
	pageWhere := where
	offset := 0
	if q.Q != "" {
		cols += ", " + rankExpr + ", snippet(posts_fts, -1, '<mark>', '</mark>', '…', 16)"
	} else {
		cols += ", NULL, NULL"
	}
	if q.Sort == "relevance" {
		order = " ORDER BY " + rankExpr + " DESC, p.id"
		if q.cursor != nil {
			offset = q.cursor.Offset
		}
	} else {
		expr, desc := sortSpec(q.Sort)
		keyExpr = expr
		dir, cmp := "ASC", ">"
		if desc {
			dir, cmp = "DESC", "<"
		}
		order = fmt.Sprintf(" ORDER BY %s %s, p.id %s", expr, dir, dir)
		if q.cursor != nil && len(q.cursor.Key) == 2 {
			pageWhere = append(append([]string{}, where...), fmt.Sprintf("(%s, p.id) %s (?, ?)", expr, cmp))
			pageArgs = append(pageArgs, q.cursor.Key[0], q.cursor.Key[1])
		}
		cols += ", " + expr
	}
	if keyExpr == "" {
		cols += ", NULL"
	}
	pageCond := ""
	if len(pageWhere) > 0 {
		pageCond = " WHERE " + strings.Join(pageWhere, " AND ")
	}
	stmt := "SELECT " + cols + from + pageCond + order + " LIMIT ? OFFSET ?"
	pageArgs = append(pageArgs, q.Limit+1, offset)
	rows, err := conn.QueryContext(ctx, stmt, pageArgs...)
	if err != nil {
		return nil, matchError(err)
	}
	defer rows.Close()
	var last []any
	n := 0
	for rows.Next() {
		var r postRow
		var sortKey any
		if err := rows.Scan(&r.id, &r.section, &r.slug, &r.path, &r.title, &r.date, &r.tagsJSON, &r.url, &r.description, &r.words, &r.body, &r.rank, &r.snippet, &sortKey); err != nil {
			return nil, err
		}
		n++
		if n > q.Limit {
			next := cursor{Sort: q.Sort, Filter: q.fingerprint()}
			if q.Sort == "relevance" {
				next.Offset = offset + q.Limit
			} else {
				next.Key = last
			}
			c := encodeCursor(next)
			out.NextCursor = &c
			break
		}
		last = []any{sortKey, r.id}
		b, err := json.Marshal(r.object(q.fields))
		if err != nil {
			return nil, err
		}
		out.Items = append(out.Items, b)
	}
	if err := rows.Err(); err != nil {
		return nil, matchError(err)
	}
	return out, nil
}

func matchError(err error) error {
	if strings.Contains(err.Error(), "fts5") {
		return &queryError{problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid search text", err.Error())}
	}
	return err
}

type postRow struct {
	id                            int64
	section, slug, path, tagsJSON string
	title, date, url, description sql.NullString
	words                         int64
	body                          sql.NullString
	rank                          sql.NullFloat64
	snippet                       sql.NullString
}

func key(section, slug string) string {
	return url.PathEscape(section) + "/" + url.PathEscape(slug)
}

func nullStr(n sql.NullString) any {
	if !n.Valid {
		return nil
	}
	return n.String
}

// object returns the selected fields as a JSON object.
func (r *postRow) object(fields map[string]bool) map[string]any {
	tags := []string{}
	json.Unmarshal([]byte(r.tagsJSON), &tags)
	all := map[string]func() any{
		"key":         func() any { return r.section + "/" + r.slug },
		"id":          func() any { return r.id },
		"section":     func() any { return r.section },
		"slug":        func() any { return r.slug },
		"path":        func() any { return r.path },
		"title":       func() any { return nullStr(r.title) },
		"date":        func() any { return nullStr(r.date) },
		"tags":        func() any { return tags },
		"url":         func() any { return nullStr(r.url) },
		"description": func() any { return nullStr(r.description) },
		"word_count":  func() any { return r.words },
		"body_md":     func() any { return r.body.String },
		"body_html":   func() any { return blogdb.Markdown(r.body.String) },
		"snippet":     func() any { return r.snippet.String },
		"rank":        func() any { return r.rank.Float64 },
	}
	out := map[string]any{}
	for f := range fields {
		if get, ok := all[f]; ok {
			out[f] = get()
		}
	}
	return out
}

func splitList(vals []string) []string {
	var out []string
	for _, v := range vals {
		for _, p := range strings.Split(v, ",") {
			if p = strings.TrimSpace(p); p != "" {
				out = append(out, p)
			}
		}
	}
	return out
}

// filterValues is the GET query string for a filter, or ok=false if the
// filter needs QUERY (tags.all).
func filterValues(f s3g.PostFilter) (url.Values, bool) {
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
	set := func(k, val string) {
		if val != "" {
			v.Set(k, val)
		}
	}
	set("since", f.Since)
	set("until", f.Until)
	set("q", f.Q)
	set("sort", f.Sort)
	set("fields", strings.Join(f.Fields, ","))
	if f.Limit != 0 {
		v.Set("limit", strconv.Itoa(f.Limit))
	}
	set("cursor", f.Cursor)
	return v, true
}

func (s *Server) postsReply(r *http.Request, q *postQuery) *reply {
	list, err := s.list(r.Context(), q)
	if err != nil {
		return errReply(err)
	}
	rep := jsonReply(http.StatusOK, list)
	if list.NextCursor != nil {
		next := q.PostFilter
		next.Cursor = *list.NextCursor
		if v, ok := filterValues(next); ok {
			rep.header.Set("Link", fmt.Sprintf(`</v1/posts?%s>; rel="next"`, v.Encode()))
		}
	}
	return rep
}

// GET /v1/posts
func (s *Server) getPosts(r *http.Request) *reply {
	v := r.URL.Query()
	f := s3g.PostFilter{
		Sections: splitList(v["section"]),
		Since:    v.Get("since"),
		Until:    v.Get("until"),
		Q:        v.Get("q"),
		Sort:     v.Get("sort"),
		Fields:   splitList(v["fields"]),
		Cursor:   v.Get("cursor"),
	}
	if tags := splitList(v["tag"]); len(tags) > 0 {
		f.Tags = &s3g.TagFilter{Any: tags}
	}
	var errs []s3g.FieldError
	if l := v.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil {
			errs = append(errs, s3g.FieldError{Name: "limit", Reason: "must be an integer"})
		}
		f.Limit = n
		if n == 0 {
			f.Limit = -1
		}
	}
	q, verrs := validate(f)
	if errs = append(errs, verrs...); len(errs) > 0 {
		return problem(http.StatusBadRequest, "invalid-parameters", "Invalid parameters", "", errs...)
	}
	return s.postsReply(r, q)
}

// QUERY /v1/posts
func (s *Server) queryPosts(r *http.Request, body []byte, _ string) *reply {
	var f s3g.PostFilter
	if err := decodeStrict(body, &f); err != nil {
		return bodyProblem(err)
	}
	q, errs := validate(f)
	if len(errs) > 0 {
		return problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid filter", "", errs...)
	}
	rep := s.postsReply(r, q)
	if v, ok := filterValues(f); ok {
		equivalent(rep, "/v1/posts", v)
	}
	return rep
}

const postCols = "id, section, slug, path, title, date, tags_json, url, description, word_count, body_md"

func scanPost(row interface{ Scan(...any) error }) (*postRow, error) {
	var r postRow
	err := row.Scan(&r.id, &r.section, &r.slug, &r.path, &r.title, &r.date, &r.tagsJSON, &r.url, &r.description, &r.words, &r.body)
	return &r, err
}

func (s *Server) postReply(r *http.Request, p *postRow) *reply {
	offers := []string{s3g.MediaJSON, s3g.MediaMarkdown, s3g.MediaHTML}
	switch negotiate(r, offers...) {
	case s3g.MediaJSON:
		fields := map[string]bool{}
		for _, f := range allFields {
			if f != "snippet" && f != "rank" {
				fields[f] = true
			}
		}
		return jsonReply(http.StatusOK, p.object(fields))
	case s3g.MediaMarkdown:
		return newReply(http.StatusOK, s3g.MediaMarkdown+"; charset=utf-8", []byte(p.body.String))
	case s3g.MediaHTML:
		rep := newReply(http.StatusOK, s3g.MediaHTML+"; charset=utf-8", []byte(blogdb.Markdown(p.body.String)))
		rep.header.Set("Content-Security-Policy", renderCSP)
		return rep
	}
	return notAcceptable(offers...)
}

// GET /v1/posts/{section}/{slug}
func (s *Server) getPost(r *http.Request, section, slug string) *reply {
	p, err := scanPost(s.db.SQL.QueryRowContext(r.Context(),
		"SELECT "+postCols+" FROM posts WHERE section = ? AND slug = ?", section, slug))
	if err == sql.ErrNoRows {
		return problem(http.StatusNotFound, "not-found", "Post not found", "No post "+section+"/"+slug+".")
	}
	if err != nil {
		return errReply(err)
	}
	return s.postReply(r, p)
}

// GET /v1/posts/{slug}
func (s *Server) getPostBySlug(r *http.Request, slug string) *reply {
	rows, err := s.db.SQL.QueryContext(r.Context(),
		"SELECT "+postCols+" FROM posts WHERE slug = ? ORDER BY section", slug)
	if err != nil {
		return errReply(err)
	}
	defer rows.Close()
	var found []*postRow
	for rows.Next() {
		p, err := scanPost(rows)
		if err != nil {
			return errReply(err)
		}
		found = append(found, p)
	}
	switch len(found) {
	case 0:
		return problem(http.StatusNotFound, "not-found", "Post not found", "No post has slug "+strconv.Quote(slug)+".")
	case 1:
		rep := s.postReply(r, found[0])
		if rep.status == http.StatusOK {
			rep.header.Set("Content-Location", "/v1/posts/"+key(found[0].section, found[0].slug))
		}
		return rep
	}
	c := s3g.Candidates{}
	for _, p := range found {
		k := key(p.section, p.slug)
		c.Candidates = append(c.Candidates, s3g.Candidate{Key: p.section + "/" + p.slug, Href: "/v1/posts/" + k})
	}
	rep := jsonReply(http.StatusMultipleChoices, c)
	rep.cacheable = false
	return rep
}
