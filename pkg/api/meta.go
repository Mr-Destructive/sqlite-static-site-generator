package api

import (
	"database/sql"
	"net/http"
	"net/url"
	"os"
	"strings"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/render"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

func (s *Server) getOpenAPI(*http.Request) *reply {
	return newReply(http.StatusOK, s3g.MediaJSON, s.openapi)
}

// GET /v1/schema
func (s *Server) getSchema(r *http.Request) *reply {
	ctx := r.Context()
	rows, err := s.db.SQL.QueryContext(ctx, `SELECT name, type, sql FROM sqlite_schema
		WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'posts_fts_%'
		ORDER BY type, name`)
	if err != nil {
		return errReply(err)
	}
	out := s3g.Schema{SchemaVersion: s.db.SchemaVersion, Tables: []s3g.Table{},
		Functions: []string{"markdown", "bm25", "highlight", "snippet"}}
	for rows.Next() {
		var t s3g.Table
		if err := rows.Scan(&t.Name, &t.Type, &t.SQL); err != nil {
			rows.Close()
			return errReply(err)
		}
		if strings.HasPrefix(t.SQL, "CREATE VIRTUAL") {
			t.Type = "virtual"
		}
		out.Tables = append(out.Tables, t)
	}
	rows.Close()
	for i := range out.Tables {
		t := &out.Tables[i]
		t.Columns = []s3g.TableColumn{}
		cols, err := s.db.SQL.QueryContext(ctx, `SELECT name, type, "notnull", pk FROM pragma_table_info(?)`, t.Name)
		if err != nil {
			return errReply(err)
		}
		for cols.Next() {
			var c s3g.TableColumn
			var pk int
			if err := cols.Scan(&c.Name, &c.Type, &c.NotNull, &pk); err != nil {
				cols.Close()
				return errReply(err)
			}
			c.PK = pk > 0
			t.Columns = append(t.Columns, c)
		}
		cols.Close()
	}
	return jsonReply(http.StatusOK, out)
}

// GET /v1/tags
func (s *Server) getTags(r *http.Request) *reply {
	rows, err := s.db.SQL.QueryContext(r.Context(), `SELECT tag, posts FROM tag_counts ORDER BY posts DESC, tag`)
	if err != nil {
		return errReply(err)
	}
	defer rows.Close()
	items := []s3g.TagCount{}
	for rows.Next() {
		var t s3g.TagCount
		if err := rows.Scan(&t.Tag, &t.Posts); err != nil {
			return errReply(err)
		}
		items = append(items, t)
	}
	return jsonReply(http.StatusOK, map[string]any{"items": items})
}

// GET /v1/sections
func (s *Server) getSections(r *http.Request) *reply {
	rows, err := s.db.SQL.QueryContext(r.Context(), `SELECT section, posts, first_date, last_date FROM sections ORDER BY posts DESC, section`)
	if err != nil {
		return errReply(err)
	}
	defer rows.Close()
	items := []s3g.Section{}
	for rows.Next() {
		var sec s3g.Section
		var first, last sql.NullString
		if err := rows.Scan(&sec.Section, &sec.Posts, &first, &last); err != nil {
			return errReply(err)
		}
		sec.FirstDate, sec.LastDate = strPtr(first), strPtr(last)
		items = append(items, sec)
	}
	return jsonReply(http.StatusOK, map[string]any{"items": items})
}

func strPtr(n sql.NullString) *string {
	if !n.Valid {
		return nil
	}
	return &n.String
}

// GET /v1/stats
func (s *Server) getStats(r *http.Request) *reply {
	ctx := r.Context()
	st := s3g.Stats{ByYear: []s3g.YearCount{}, Database: s3g.DBInfo{
		SchemaVersion: s.db.SchemaVersion, ETag: s.db.ETag, SizeBytes: s.db.Size}}
	var first, last sql.NullString
	err := s.db.SQL.QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM posts),
		(SELECT COUNT(DISTINCT section) FROM posts),
		(SELECT COUNT(*) FROM tags),
		(SELECT COALESCE(SUM(word_count), 0) FROM posts),
		(SELECT MIN(date) FROM posts),
		(SELECT MAX(date) FROM posts),
		(SELECT value FROM meta WHERE key = 'source_sha256')`).
		Scan(&st.Posts, &st.Sections, &st.Tags, &st.Words, &first, &last, &st.Database.SourceSHA256)
	if err != nil {
		return errReply(err)
	}
	st.FirstDate, st.LastDate = strPtr(first), strPtr(last)
	rows, err := s.db.SQL.QueryContext(ctx, `SELECT substr(date, 1, 4) AS y, COUNT(*) FROM posts
		WHERE date IS NOT NULL GROUP BY y ORDER BY y`)
	if err != nil {
		return errReply(err)
	}
	defer rows.Close()
	for rows.Next() {
		var y s3g.YearCount
		if err := rows.Scan(&y.Year, &y.Posts); err != nil {
			return errReply(err)
		}
		st.ByYear = append(st.ByYear, y)
	}
	return jsonReply(http.StatusOK, st)
}

// GET /v1/db and /data/s3g.db. http.ServeContent handles HEAD, Range,
// If-None-Match and If-Modified-Since.
func (s *Server) serveDB(w http.ResponseWriter, r *http.Request) {
	if s.opt.DBRedirect != "" {
		w.Header().Set("Cache-Control", cacheControl)
		http.Redirect(w, r, s.opt.DBRedirect, http.StatusTemporaryRedirect)
		return
	}
	f, err := os.Open(s.db.Path)
	if err != nil {
		s.write(w, r, errReply(err))
		return
	}
	defer f.Close()
	h := w.Header()
	h.Set("Content-Type", s3g.MediaSQLite)
	h.Set("Content-Disposition", `attachment; filename="s3g.db"`)
	h.Set("ETag", s.db.ETag)
	h.Set("Cache-Control", cacheControl)
	http.ServeContent(w, r, "s3g.db", s.db.ModTime, f)
}

// lookup finds the fields render.Hydrate adds.
func (s *Server) lookup(r *http.Request) render.Lookup {
	return func(section, slug string) (*render.Extra, error) {
		q := `SELECT title, date, body_md, description FROM posts WHERE slug = ?`
		args := []any{slug}
		if section != "" {
			q += ` AND section = ?`
			args = append(args, section)
		}
		var e render.Extra
		var title, date, desc sql.NullString
		var body string
		err := s.db.SQL.QueryRowContext(r.Context(), q+` ORDER BY section LIMIT 1`, args...).Scan(&title, &date, &body, &desc)
		if err == sql.ErrNoRows {
			return nil, nil
		}
		if err != nil {
			return nil, err
		}
		e.Title, e.Date, e.BodyMD, e.Description = nullStr(title), nullStr(date), body, nullStr(desc)
		return &e, nil
	}
}

func (s *Server) render(r *http.Request, req s3g.RenderRequest) *reply {
	switch req.Mode {
	case "":
		req.Mode = "auto"
	case "auto", "list", "post":
	default:
		return problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid render request", "",
			s3g.FieldError{Name: "mode", Reason: "must be auto, list or post"})
	}
	offers := []string{s3g.MediaHTML, s3g.MediaJSON}
	mt := negotiate(r, offers...)
	if mt == "" {
		return notAcceptable(offers...)
	}
	res, err := s.execute(r.Context(), req.SQL, req.Params, DefaultMaxRows)
	if err != nil {
		return errReply(err)
	}
	cols := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		cols[i] = c.Name
	}
	cols, rows, err := render.Hydrate(cols, res.Rows, s.lookup(r))
	if err != nil {
		return errReply(err)
	}
	p := s3g.SharePayload{SQL: strings.TrimSuffix(strings.TrimSpace(req.SQL), ";"), Columns: cols, Rows: rows, Mode: req.Mode, Version: 1}
	if req.Vars != nil {
		p.Vars = *req.Vars
	}
	if req.Templates != nil {
		p.Templates = *req.Templates
	}
	share, err := render.ShareURL(s.opt.ShareBase, p)
	if err != nil {
		return errReply(err)
	}
	page := render.Page(p, blogdb.Markdown)
	var rep *reply
	if mt == s3g.MediaJSON {
		rep = jsonReply(http.StatusOK, s3g.RenderResult{ShareURL: share, HTML: page, Payload: p})
	} else {
		rep = newReply(http.StatusOK, s3g.MediaHTML+"; charset=utf-8", []byte(page))
		rep.header.Set("Content-Security-Policy", renderCSP)
	}
	// The share link carries a fragment, which Content-Location cannot.
	if len(share) < 8000 {
		rep.header.Set("Link", "<"+share+`>; rel="alternate"; type="text/html"`)
	}
	return rep
}

// GET /v1/render
func (s *Server) getRender(r *http.Request) *reply {
	v := r.URL.Query()
	req := s3g.RenderRequest{SQL: v.Get("sql"), Mode: v.Get("mode")}
	if req.SQL == "" {
		return problem(http.StatusBadRequest, "invalid-parameters", "Invalid parameters", "",
			s3g.FieldError{Name: "sql", Reason: "is required"})
	}
	params, rep := parseParamsString(v.Get("params"))
	if rep != nil {
		return rep
	}
	req.Params = params
	if t, d := v.Get("title"), v.Get("description"); t != "" || d != "" {
		req.Vars = &s3g.RenderVars{Title: t, Description: d}
	}
	return s.render(r, req)
}

// QUERY /v1/render
func (s *Server) queryRender(r *http.Request, body []byte, _ string) *reply {
	var req s3g.RenderRequest
	if err := decodeStrict(body, &req); err != nil {
		return bodyProblem(err)
	}
	if strings.TrimSpace(req.SQL) == "" {
		return problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid render request", "",
			s3g.FieldError{Name: "sql", Reason: "is required"})
	}
	rep := s.render(r, req)
	if req.Templates == nil && (req.Vars == nil || req.Vars.LayoutClass == "") {
		v := url.Values{"sql": {req.SQL}}
		if req.Mode != "" {
			v.Set("mode", req.Mode)
		}
		if req.Params != nil {
			if b, err := jsonString(req.Params); err == nil {
				v.Set("params", b)
			}
		}
		if req.Vars != nil {
			if req.Vars.Title != "" {
				v.Set("title", req.Vars.Title)
			}
			if req.Vars.Description != "" {
				v.Set("description", req.Vars.Description)
			}
		}
		equivalent(rep, "/v1/render", v)
	}
	return rep
}
