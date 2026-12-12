package api

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/sqlguard"
)

// sqliteCode matches the " (1)" result code modernc appends to messages.
var sqliteCode = regexp.MustCompile(` \(\d+\)$`)

// queryError is a failed user query, with the reply to send.
type queryError struct{ rep *reply }

func (e *queryError) Error() string { return string(e.rep.body) }

// bindArgs converts JSON params to database/sql arguments.
func bindArgs(params any) ([]any, error) {
	conv := func(v any) (any, error) {
		switch x := v.(type) {
		case nil, string:
			return x, nil
		case bool:
			if x {
				return int64(1), nil
			}
			return int64(0), nil
		case json.Number:
			if i, err := x.Int64(); err == nil {
				return i, nil
			}
			return x.Float64()
		case float64:
			if x == float64(int64(x)) {
				return int64(x), nil
			}
			return x, nil
		default:
			return nil, fmt.Errorf("parameter values must be strings, numbers, booleans or null")
		}
	}
	switch p := params.(type) {
	case nil:
		return nil, nil
	case []any:
		out := make([]any, len(p))
		for i, v := range p {
			c, err := conv(v)
			if err != nil {
				return nil, err
			}
			out[i] = c
		}
		return out, nil
	case map[string]any:
		out := make([]any, 0, len(p))
		for k, v := range p {
			c, err := conv(v)
			if err != nil {
				return nil, err
			}
			out = append(out, sql.Named(strings.TrimLeft(k, ":@$"), c))
		}
		return out, nil
	default:
		return nil, fmt.Errorf("params must be a JSON array or object")
	}
}

// execute runs untrusted SQL under every guard and returns the result.
func (s *Server) execute(ctx context.Context, q string, params any, maxRows int) (*s3g.QueryResult, error) {
	if err := sqlguard.Check(q); err != nil {
		return nil, &queryError{problem(http.StatusUnprocessableEntity, "sql-rejected", "Query rejected", err.Error())}
	}
	args, err := bindArgs(params)
	if err != nil {
		return nil, &queryError{problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid parameters", err.Error())}
	}
	if maxRows <= 0 {
		maxRows = DefaultMaxRows
	}
	ctx, cancel := context.WithTimeout(ctx, s.opt.Timeout)
	defer cancel()
	// Bound the queries running at once, so parallel requests cannot
	// multiply the memory and CPU one query may use.
	select {
	case s.slots <- struct{}{}:
		defer func() { <-s.slots }()
	case <-ctx.Done():
		return nil, &queryError{busy()}
	}
	start := time.Now()

	conn, err := s.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()

	sqlErr := func(err error) error {
		if ctx.Err() != nil {
			return &queryError{problem(http.StatusUnprocessableEntity, "query-timeout", "Query timed out",
				fmt.Sprintf("The query ran longer than %s and was stopped.", s.opt.Timeout))}
		}
		msg := sqliteCode.ReplaceAllString(strings.TrimPrefix(err.Error(), "SQL logic error: "), "")
		return &queryError{problem(http.StatusUnprocessableEntity, "sql-error", "SQL error", msg)}
	}
	rows, err := conn.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, sqlErr(err)
	}
	defer rows.Close()
	types, err := rows.ColumnTypes()
	if err != nil {
		return nil, sqlErr(err)
	}
	res := &s3g.QueryResult{Columns: make([]s3g.Column, len(types)), Rows: [][]any{}}
	for i, t := range types {
		res.Columns[i].Name = t.Name()
		if dt := t.DatabaseTypeName(); dt != "" {
			res.Columns[i].Type = &dt
		}
	}
	size := 0
	for rows.Next() {
		if len(res.Rows) >= maxRows {
			res.Truncated = true
			break
		}
		vals := make([]any, len(types))
		ptrs := make([]any, len(types))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, sqlErr(err)
		}
		// Check the encoded size before keeping the row, so the result
		// never grows past MaxResultBytes.
		rowSize := 0
		for _, v := range vals {
			rowSize += encodedSize(v)
		}
		if size+rowSize > MaxResultBytes {
			if len(res.Rows) == 0 {
				return nil, &queryError{problem(http.StatusUnprocessableEntity, "result-too-large", "Result too large",
					fmt.Sprintf("One row of the result is larger than the %d byte limit.", MaxResultBytes))}
			}
			res.Truncated = true
			break
		}
		size += rowSize
		for i, v := range vals {
			switch x := v.(type) {
			case []byte:
				vals[i] = base64.StdEncoding.EncodeToString(x)
			case time.Time:
				vals[i] = x.Format(time.RFC3339Nano)
			}
		}
		res.Rows = append(res.Rows, vals)
	}
	if err := rows.Err(); err != nil {
		return nil, sqlErr(err)
	}
	res.RowCount = len(res.Rows)
	res.ElapsedMS = float64(time.Since(start).Microseconds()) / 1000
	return res, nil
}

// encodedSize is an upper bound on the bytes v takes in a JSON result.
func encodedSize(v any) int {
	switch x := v.(type) {
	case []byte:
		return (len(x)+2)/3*4 + 3
	case string:
		n := len(x) + 3
		for i := 0; i < len(x); i++ {
			switch c := x[i]; {
			case c < 0x20 || c == '"' || c == '\\':
				n += 5 // \u00XX
			case c >= 0x80:
				n += 2 // invalid UTF-8 becomes U+FFFD; U+2028 becomes \u2028
			}
		}
		return n
	default:
		return 32
	}
}

func busy() *reply {
	rep := problem(http.StatusServiceUnavailable, "busy", "Server busy",
		"Too many queries are running. Try again shortly.")
	rep.header.Set("Retry-After", "1")
	return rep
}

func errReply(err error) *reply {
	var qe *queryError
	if errors.As(err, &qe) {
		return qe.rep
	}
	return problem(http.StatusInternalServerError, "internal", "Internal error", err.Error())
}

var formatTypes = map[string]string{"json": s3g.MediaJSON, "csv": s3g.MediaCSV, "ndjson": s3g.MediaNDJSON}

// resultFormat picks the media type from an explicit format, else Accept.
func resultFormat(r *http.Request, format string) (string, *reply) {
	if format == "" {
		format = r.URL.Query().Get("format")
	}
	if format != "" {
		mt, ok := formatTypes[format]
		if !ok {
			return "", problem(http.StatusBadRequest, "invalid-parameters", "Invalid parameters", "",
				s3g.FieldError{Name: "format", Reason: "must be json, csv or ndjson"})
		}
		return mt, nil
	}
	offers := []string{s3g.MediaJSON, s3g.MediaCSV, s3g.MediaNDJSON}
	mt := negotiate(r, offers...)
	if mt == "" {
		return "", notAcceptable(offers...)
	}
	return mt, nil
}

func parseMaxRows(v string) (int, *reply) {
	if v == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil || n < 1 || n > MaxRowsLimit {
		return 0, problem(http.StatusBadRequest, "invalid-parameters", "Invalid parameters", "",
			s3g.FieldError{Name: "max_rows", Reason: fmt.Sprintf("must be an integer from 1 to %d", MaxRowsLimit)})
	}
	return n, nil
}

// encodeResult writes a result in the given media type.
func encodeResult(res *s3g.QueryResult, mt string) *reply {
	var buf bytes.Buffer
	switch mt {
	case s3g.MediaCSV:
		w := csv.NewWriter(&buf)
		head := make([]string, len(res.Columns))
		for i, c := range res.Columns {
			head[i] = c.Name
		}
		w.Write(head)
		for _, row := range res.Rows {
			rec := make([]string, len(row))
			for i, v := range row {
				rec[i] = cell(v)
			}
			w.Write(rec)
		}
		w.Flush()
		mt += "; charset=utf-8; header=present"
	case s3g.MediaNDJSON:
		enc := json.NewEncoder(&buf)
		enc.SetEscapeHTML(false)
		for _, row := range res.Rows {
			obj := make(orderedRow, len(row))
			for i, v := range row {
				obj[i] = kv{res.Columns[i].Name, v}
			}
			enc.Encode(obj)
		}
	default:
		rep := jsonReply(http.StatusOK, res)
		resultHeaders(rep, res)
		return rep
	}
	rep := newReply(http.StatusOK, mt, buf.Bytes())
	resultHeaders(rep, res)
	return rep
}

func resultHeaders(rep *reply, res *s3g.QueryResult) {
	rep.header.Set("Server-Timing", fmt.Sprintf("db;dur=%.3f", res.ElapsedMS))
	if res.Truncated {
		rep.header.Set("S3G-Truncated", "true")
	}
}

func cell(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case float64:
		return strconv.FormatFloat(x, 'g', -1, 64)
	default:
		return fmt.Sprint(x)
	}
}

type kv struct {
	k string
	v any
}

// orderedRow is a JSON object that keeps column order.
type orderedRow []kv

func (o orderedRow) MarshalJSON() ([]byte, error) {
	var buf bytes.Buffer
	buf.WriteByte('{')
	for i, e := range o {
		if i > 0 {
			buf.WriteByte(',')
		}
		k, _ := json.Marshal(e.k)
		v, err := json.Marshal(e.v)
		if err != nil {
			return nil, err
		}
		buf.Write(k)
		buf.WriteByte(':')
		buf.Write(v)
	}
	buf.WriteByte('}')
	return buf.Bytes(), nil
}

func parseParamsString(v string) (any, *reply) {
	if v == "" {
		return nil, nil
	}
	var p any
	dec := json.NewDecoder(strings.NewReader(v))
	dec.UseNumber()
	if err := dec.Decode(&p); err != nil {
		return nil, problem(http.StatusBadRequest, "invalid-parameters", "Invalid parameters", "",
			s3g.FieldError{Name: "params", Reason: "must be a JSON array or object: " + err.Error()})
	}
	return p, nil
}

// GET /v1/query?sql=...
func (s *Server) getQuery(r *http.Request) *reply {
	q := r.URL.Query()
	sqlText := q.Get("sql")
	if sqlText == "" {
		return problem(http.StatusBadRequest, "invalid-parameters", "Invalid parameters", "",
			s3g.FieldError{Name: "sql", Reason: "is required"})
	}
	params, rep := parseParamsString(q.Get("params"))
	if rep != nil {
		return rep
	}
	maxRows, rep := parseMaxRows(q.Get("max_rows"))
	if rep != nil {
		return rep
	}
	mt, rep := resultFormat(r, "")
	if rep != nil {
		return rep
	}
	res, err := s.execute(r.Context(), sqlText, params, maxRows)
	if err != nil {
		return errReply(err)
	}
	return encodeResult(res, mt)
}

// QUERY /v1/query
func (s *Server) queryQuery(r *http.Request, body []byte, mt string) *reply {
	var req s3g.QueryRequest
	if mt == s3g.MediaSQL {
		req.SQL = string(body)
	} else if err := decodeStrict(body, &req); err != nil {
		return bodyProblem(err)
	}
	if strings.TrimSpace(req.SQL) == "" {
		return problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid query", "",
			s3g.FieldError{Name: "sql", Reason: "is required"})
	}
	if req.MaxRows == 0 {
		n, rep := parseMaxRows(r.URL.Query().Get("max_rows"))
		if rep != nil {
			return rep
		}
		req.MaxRows = n
	} else if req.MaxRows < 1 || req.MaxRows > MaxRowsLimit {
		return problem(http.StatusUnprocessableEntity, "invalid-query", "Invalid query", "",
			s3g.FieldError{Name: "max_rows", Reason: fmt.Sprintf("must be from 1 to %d", MaxRowsLimit)})
	}
	format, rep := resultFormat(r, req.Format)
	if rep != nil {
		return rep
	}
	res, err := s.execute(r.Context(), req.SQL, req.Params, req.MaxRows)
	if err != nil {
		return errReply(err)
	}
	out := encodeResult(res, format)
	eq := url.Values{"sql": {req.SQL}}
	if req.Params != nil {
		b, _ := json.Marshal(req.Params)
		eq.Set("params", string(b))
	}
	if req.MaxRows > 0 {
		eq.Set("max_rows", strconv.Itoa(req.MaxRows))
	}
	if req.Format != "" {
		eq.Set("format", req.Format)
	} else if f := r.URL.Query().Get("format"); f != "" {
		eq.Set("format", f)
	}
	equivalent(out, "/v1/query", eq)
	return out
}

// legacy /api/query, kept for old callers. Same guard, old shapes.
func (s *Server) legacy(r *http.Request, sqlText string, args []any) *reply {
	res, err := s.execute(r.Context(), sqlText, args, DefaultMaxRows)
	if err != nil {
		var qe *queryError
		msg := err.Error()
		if errors.As(err, &qe) {
			var p s3g.Problem
			json.Unmarshal(qe.rep.body, &p)
			msg = p.Detail
		}
		rep := jsonReply(http.StatusBadRequest, map[string]string{"error": msg})
		rep.cacheable = false
		return deprecate(rep)
	}
	cols := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		cols[i] = c.Name
	}
	return deprecate(jsonReply(http.StatusOK, map[string]any{"columns": cols, "rows": res.Rows}))
}

func deprecate(rep *reply) *reply {
	rep.header.Set("Deprecation", "true")
	rep.header.Set("Link", `</v1/query>; rel="successor-version"`)
	return rep
}

func (s *Server) legacyGet(r *http.Request) *reply {
	q := r.URL.Query()
	var args []any
	if a := q.Get("args"); a != "" {
		if err := json.Unmarshal([]byte(a), &args); err != nil {
			return deprecate(jsonReply(http.StatusBadRequest, map[string]string{"error": "Invalid args JSON"}))
		}
	}
	return s.legacy(r, q.Get("sql"), args)
}

func (s *Server) legacyPost(r *http.Request, body []byte) *reply {
	var req struct {
		SQL  string `json:"sql"`
		Args []any  `json:"args"`
	}
	if len(bytes.TrimSpace(body)) > 0 {
		if err := json.Unmarshal(body, &req); err != nil {
			return deprecate(jsonReply(http.StatusBadRequest, map[string]string{"error": "Invalid JSON body"}))
		}
	}
	rep := s.legacy(r, req.SQL, req.Args)
	rep.cacheable = false
	return rep
}

func jsonString(v any) (string, error) {
	b, err := json.Marshal(v)
	return string(b), err
}
