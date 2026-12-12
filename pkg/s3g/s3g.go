// Package s3g holds the wire types of the s3g API and the files shared by
// the server and the CLI: the OpenAPI document and the render templates.
package s3g

import (
	_ "embed"
	"encoding/json"
	"fmt"

	"github.com/Mr-Destructive/sqlite-static-site-generator/docs/s3g/templates"
)

// OpenAPIYAML is pkg/s3g/openapi.yaml.
//
//go:embed openapi.yaml
var OpenAPIYAML []byte

// LayoutTemplate and PostTemplate are the default render templates, also
// fetched by public/render.html.
var (
	LayoutTemplate = templates.Layout
	PostTemplate   = templates.Post
)

// Media types.
const (
	MediaJSON     = "application/json"
	MediaProblem  = "application/problem+json"
	MediaSQL      = "application/sql"
	MediaCSV      = "text/csv"
	MediaNDJSON   = "application/x-ndjson"
	MediaMarkdown = "text/markdown"
	MediaHTML     = "text/html"
	MediaSQLite   = "application/vnd.sqlite3"
)

// MethodQuery is the HTTP QUERY method (RFC 10008).
const MethodQuery = "QUERY"

// Problem is an RFC 9457 problem details object.
type Problem struct {
	Type     string       `json:"type"`
	Title    string       `json:"title"`
	Status   int          `json:"status"`
	Detail   string       `json:"detail,omitempty"`
	Instance string       `json:"instance,omitempty"`
	Errors   []FieldError `json:"errors,omitempty"`
}

// FieldError names one invalid input.
type FieldError struct {
	Name   string `json:"name"`
	Reason string `json:"reason"`
}

func (p *Problem) Error() string {
	if p.Detail != "" {
		return fmt.Sprintf("%s: %s", p.Title, p.Detail)
	}
	return p.Title
}

// QueryRequest is the JSON body of QUERY /v1/query.
type QueryRequest struct {
	SQL     string `json:"sql"`
	Params  any    `json:"params,omitempty"` // []any or map[string]any
	Format  string `json:"format,omitempty"`
	MaxRows int    `json:"max_rows,omitempty"`
}

// Column describes one result column.
type Column struct {
	Name string  `json:"name"`
	Type *string `json:"type"`
}

// QueryResult is the JSON result of /v1/query.
type QueryResult struct {
	Columns   []Column `json:"columns"`
	Rows      [][]any  `json:"rows"`
	RowCount  int      `json:"row_count"`
	Truncated bool     `json:"truncated"`
	// ElapsedMS is sent in the Server-Timing header, not the body, so
	// that equal results have equal ETags.
	ElapsedMS float64 `json:"-"`
}

// TagFilter matches posts by tag.
type TagFilter struct {
	Any []string `json:"any,omitempty"`
	All []string `json:"all,omitempty"`
}

// PostFilter is the JSON body of QUERY /v1/posts.
type PostFilter struct {
	Sections []string   `json:"sections,omitempty"`
	Tags     *TagFilter `json:"tags,omitempty"`
	Since    string     `json:"since,omitempty"`
	Until    string     `json:"until,omitempty"`
	Q        string     `json:"q,omitempty"`
	Sort     string     `json:"sort,omitempty"`
	Fields   []string   `json:"fields,omitempty"`
	Limit    int        `json:"limit,omitempty"`
	Cursor   string     `json:"cursor,omitempty"`
}

// Post is a post or a post summary. Fields not selected are zero.
type Post struct {
	Key         string   `json:"key"`
	ID          int64    `json:"id,omitempty"`
	Section     string   `json:"section,omitempty"`
	Slug        string   `json:"slug,omitempty"`
	Path        string   `json:"path,omitempty"`
	Title       *string  `json:"title,omitempty"`
	Date        *string  `json:"date,omitempty"`
	Tags        []string `json:"tags,omitempty"`
	URL         *string  `json:"url,omitempty"`
	Description *string  `json:"description,omitempty"`
	WordCount   int      `json:"word_count,omitempty"`
	BodyMD      string   `json:"body_md,omitempty"`
	BodyHTML    string   `json:"body_html,omitempty"`
	Snippet     string   `json:"snippet,omitempty"`
	Rank        float64  `json:"rank,omitempty"`
}

// PostList is one page of posts.
type PostList struct {
	Items      []json.RawMessage `json:"items"`
	Total      int               `json:"total"`
	Limit      int               `json:"limit"`
	NextCursor *string           `json:"next_cursor"`
}

// Posts decodes the items.
func (l *PostList) Posts() ([]Post, error) {
	out := make([]Post, len(l.Items))
	for i, raw := range l.Items {
		if err := json.Unmarshal(raw, &out[i]); err != nil {
			return nil, err
		}
	}
	return out, nil
}

// Candidates is the 300 response of GET /v1/posts/{slug}.
type Candidates struct {
	Candidates []Candidate `json:"candidates"`
}

// Candidate is one post a bare slug may refer to.
type Candidate struct {
	Key  string `json:"key"`
	Href string `json:"href"`
}

// TagCount is one item of /v1/tags.
type TagCount struct {
	Tag   string `json:"tag"`
	Posts int    `json:"posts"`
}

// Section is one item of /v1/sections.
type Section struct {
	Section   string  `json:"section"`
	Posts     int     `json:"posts"`
	FirstDate *string `json:"first_date"`
	LastDate  *string `json:"last_date"`
}

// YearCount is posts per year.
type YearCount struct {
	Year  string `json:"year"`
	Posts int    `json:"posts"`
}

// Stats is /v1/stats.
type Stats struct {
	Posts     int         `json:"posts"`
	Sections  int         `json:"sections"`
	Tags      int         `json:"tags"`
	Words     int         `json:"words"`
	FirstDate *string     `json:"first_date"`
	LastDate  *string     `json:"last_date"`
	ByYear    []YearCount `json:"by_year"`
	Database  DBInfo      `json:"database"`
}

// DBInfo describes the database file.
type DBInfo struct {
	SchemaVersion int    `json:"schema_version"`
	ETag          string `json:"etag"`
	SizeBytes     int64  `json:"size_bytes"`
	SourceSHA256  string `json:"source_sha256"`
}

// Schema is /v1/schema.
type Schema struct {
	SchemaVersion int      `json:"schema_version"`
	Tables        []Table  `json:"tables"`
	Functions     []string `json:"functions"`
}

// Table is a table, view or virtual table.
type Table struct {
	Name    string        `json:"name"`
	Type    string        `json:"type"`
	SQL     string        `json:"sql"`
	Columns []TableColumn `json:"columns"`
}

// TableColumn is one column of a Table.
type TableColumn struct {
	Name    string `json:"name"`
	Type    string `json:"type"`
	NotNull bool   `json:"notnull"`
	PK      bool   `json:"pk"`
}

// RenderVars override values in the templates.
type RenderVars struct {
	Title       string `json:"title,omitempty"`
	Description string `json:"description,omitempty"`
	LayoutClass string `json:"layout_class,omitempty"`
}

// RenderTemplates replace the default templates.
type RenderTemplates struct {
	Layout string `json:"layout,omitempty"`
	Post   string `json:"post,omitempty"`
}

// RenderRequest is the JSON body of QUERY /v1/render.
type RenderRequest struct {
	SQL       string           `json:"sql"`
	Params    any              `json:"params,omitempty"`
	Mode      string           `json:"mode,omitempty"`
	Vars      *RenderVars      `json:"vars,omitempty"`
	Templates *RenderTemplates `json:"templates,omitempty"`
}

// SharePayload is version 1 of the payload in a share link, as made by
// the browser shell.
type SharePayload struct {
	SQL       string          `json:"sql"`
	Columns   []string        `json:"columns"`
	Rows      [][]any         `json:"rows"`
	Mode      string          `json:"mode"`
	Vars      RenderVars      `json:"vars"`
	Templates RenderTemplates `json:"templates"`
	Error     string          `json:"error"`
	Version   int             `json:"version"`
}

// RenderResult is the JSON representation of /v1/render.
type RenderResult struct {
	ShareURL string       `json:"share_url"`
	HTML     string       `json:"html"`
	Payload  SharePayload `json:"payload"`
}
