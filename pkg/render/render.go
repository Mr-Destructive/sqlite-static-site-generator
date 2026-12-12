// Package render turns a query result into the HTML page and share link
// that the browser shell makes. public/render.html is the browser side of
// the same logic; keep the two in step.
package render

import (
	"encoding/json"
	"fmt"
	"html"
	"regexp"
	"strings"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

// DefaultShareBase is where share links point.
const DefaultShareBase = "https://s3g.meetgor.com/public/render.html"

// Extra holds the post fields used to fill in a row that has a slug.
type Extra struct {
	Title, Date, BodyMD, Description any
}

// Lookup finds a post by section (may be empty) and slug.
type Lookup func(section, slug string) (*Extra, error)

func colIndex(cols []string, names ...string) int {
	for _, n := range names {
		for i, c := range cols {
			if strings.EqualFold(c, n) {
				return i
			}
		}
	}
	return -1
}

// Hydrate adds title, date, body_md and description columns when the
// result has a slug column but no body column, as the shell does. It
// returns new slices.
func Hydrate(cols []string, rows [][]any, lookup Lookup) ([]string, [][]any, error) {
	slugIdx := colIndex(cols, "slug")
	if slugIdx < 0 || colIndex(cols, "body_md", "content", "html", "body_html") >= 0 {
		return cols, rows, nil
	}
	secIdx := colIndex(cols, "section")
	extras := make([]*Extra, len(rows))
	for i, r := range rows {
		slug, _ := r[slugIdx].(string)
		if slug == "" {
			continue
		}
		sec := ""
		if secIdx >= 0 {
			sec, _ = r[secIdx].(string)
		}
		e, err := lookup(sec, slug)
		if err != nil {
			return nil, nil, err
		}
		extras[i] = e
	}
	outCols := append([]string{}, cols...)
	outRows := make([][]any, len(rows))
	for i, r := range rows {
		outRows[i] = append([]any{}, r...)
	}
	add := func(name string, get func(*Extra) any) {
		for _, c := range outCols {
			if c == name {
				return
			}
		}
		outCols = append(outCols, name)
		for i := range outRows {
			var v any = ""
			if e := extras[i]; e != nil {
				if x := get(e); x != nil {
					v = x
				}
			}
			outRows[i] = append(outRows[i], v)
		}
	}
	add("title", func(e *Extra) any { return e.Title })
	add("date", func(e *Extra) any { return e.Date })
	add("body_md", func(e *Extra) any { return e.BodyMD })
	add("description", func(e *Extra) any { return e.Description })
	return outCols, outRows, nil
}

var placeholder = regexp.MustCompile(`\{\{\s*(\w+)\s*\}\}`)

// fill replaces {{name}} placeholders. Values in raw are inserted as is;
// all others are HTML-escaped.
func fill(tpl string, vars map[string]string, raw map[string]bool) string {
	return placeholder.ReplaceAllStringFunc(tpl, func(m string) string {
		name := placeholder.FindStringSubmatch(m)[1]
		v, ok := vars[name]
		if !ok {
			return m
		}
		if raw[name] {
			return v
		}
		return html.EscapeString(v)
	})
}

func str(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	case []byte:
		return string(x)
	case float64:
		b, _ := json.Marshal(x)
		return string(b)
	default:
		return fmt.Sprint(x)
	}
}

func rowValue(row []any, cols []string, names ...string) string {
	if i := colIndex(cols, names...); i >= 0 && i < len(row) {
		return str(row[i])
	}
	return ""
}

// Page renders the payload as a full HTML page. markdown converts a
// body_md value to HTML.
func Page(p s3g.SharePayload, markdown func(string) string) string {
	layout, post := p.Templates.Layout, p.Templates.Post
	if layout == "" {
		layout = s3g.LayoutTemplate
	}
	if post == "" {
		post = s3g.PostTemplate
	}
	if p.Error != "" {
		return fill(layout, map[string]string{"title": "s3g render", "body": "<pre>" + html.EscapeString(p.Error) + "</pre>"}, map[string]bool{"body": true})
	}
	one := func(row []any) string {
		content := rowValue(row, p.Columns, "html", "body_html")
		if content == "" {
			if md := rowValue(row, p.Columns, "body_md", "content"); md != "" {
				content = markdown(md)
			}
		}
		title := rowValue(row, p.Columns, "title")
		if title == "" {
			title = p.Vars.Title
		}
		if title == "" {
			title = "Untitled"
		}
		desc := rowValue(row, p.Columns, "description", "excerpt")
		if desc == "" {
			desc = p.Vars.Description
		}
		return fill(post, map[string]string{
			"title":       title,
			"date":        rowValue(row, p.Columns, "date", "published_at", "created_at", "updated_at"),
			"description": desc,
			"content":     content,
		}, map[string]bool{"content": true})
	}
	var body string
	switch {
	case len(p.Rows) == 0:
		body = "<p>No rows</p>"
	case p.Mode == "post":
		body = one(p.Rows[0])
	case p.Mode == "list" || len(p.Rows) > 1:
		parts := make([]string, len(p.Rows))
		for i, r := range p.Rows {
			parts[i] = one(r)
		}
		body = strings.Join(parts, "\n")
	default:
		body = one(p.Rows[0])
	}
	pageTitle := p.Vars.Title
	if pageTitle == "" && len(p.Rows) > 0 {
		pageTitle = rowValue(p.Rows[0], p.Columns, "title")
	}
	if pageTitle == "" {
		pageTitle = "s3g render"
	}
	return fill(layout, map[string]string{
		"title":        pageTitle,
		"body":         body,
		"layout_class": p.Vars.LayoutClass,
	}, map[string]bool{"body": true})
}

// ShareURL returns base#payload=<lz-string of the payload JSON>, the link
// format the shell makes and public/render.html reads.
func ShareURL(base string, p s3g.SharePayload) (string, error) {
	var b strings.Builder
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false) // match JSON.stringify
	if err := enc.Encode(p); err != nil {
		return "", err
	}
	return base + "#payload=" + CompressToEncodedURIComponent(strings.TrimSuffix(b.String(), "\n")), nil
}
