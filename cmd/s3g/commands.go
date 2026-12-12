package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	neturl "net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"

	"github.com/spf13/cobra"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/api"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/blogdb"
	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
)

// format flags shared by commands that print results.
type formatFlags struct{ json, csv, ndjson bool }

func (f *formatFlags) add(cmd *cobra.Command, csv bool) {
	cmd.Flags().BoolVar(&f.json, "json", false, "print JSON")
	cmd.Flags().BoolVar(&f.ndjson, "ndjson", false, "print one JSON object per line")
	if csv {
		cmd.Flags().BoolVar(&f.csv, "csv", false, "print CSV")
		cmd.MarkFlagsMutuallyExclusive("json", "csv", "ndjson")
	} else {
		cmd.MarkFlagsMutuallyExclusive("json", "ndjson")
	}
}

func (f formatFlags) name() string {
	switch {
	case f.json:
		return "json"
	case f.csv:
		return "csv"
	case f.ndjson:
		return "ndjson"
	}
	return ""
}

// paramValue turns a command-line value into a number when it looks
// like one, so "LIMIT ?" works with -p 5.
func paramValue(s string) any {
	if i, err := strconv.ParseInt(s, 10, 64); err == nil {
		return i
	}
	if f, err := strconv.ParseFloat(s, 64); err == nil && !strings.ContainsAny(s, "xX") {
		return f
	}
	return s
}

type queryOpts struct {
	sql       string
	file      string
	fromStdin bool
	params    []string
	named     []string
	maxRows   int
	format    formatFlags
}

func (a *app) queryCmd() *cobra.Command {
	var o queryOpts
	cmd := &cobra.Command{
		Use:   "query [SQL]",
		Short: "Run one read-only SQL query",
		Long: `Run one read-only SQL query (SELECT, WITH, VALUES or EXPLAIN).

SQL comes from the argument, from --file, or from stdin when the argument
is "-" or missing. Output is a table on a terminal and tab-separated
values otherwise, unless --json, --csv or --ndjson is given.`,
		Example: `  s3g query "SELECT section, COUNT(*) AS n FROM posts GROUP BY section"
  s3g query -p til -p 3 "SELECT title FROM posts WHERE section = ? LIMIT ?"
  s3g query -n q=sqlite "SELECT p.title FROM posts_fts JOIN posts p ON p.id = posts_fts.rowid WHERE posts_fts MATCH :q"
  echo "SELECT COUNT(*) FROM posts" | s3g query --csv`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if len(args) == 1 && args[0] != "-" {
				o.sql = args[0]
			} else if o.file == "" {
				o.fromStdin = true
			}
			return a.runQuery(cmd.Context(), o)
		},
	}
	f := cmd.Flags()
	f.StringVarP(&o.file, "file", "f", "", "read SQL from this file")
	f.StringArrayVarP(&o.params, "param", "p", nil, "value for the next ? placeholder (repeatable)")
	f.StringArrayVarP(&o.named, "named", "n", nil, "NAME=VALUE for a :NAME placeholder (repeatable)")
	f.IntVar(&o.maxRows, "max-rows", 0, "row cap, 1 to 10000 (default 1000)")
	o.format.add(cmd, true)
	return cmd
}

func (a *app) runQuery(ctx context.Context, o queryOpts) error {
	switch {
	case o.file != "":
		b, err := os.ReadFile(o.file)
		if err != nil {
			return usageError{err}
		}
		o.sql = string(b)
	case o.fromStdin:
		b, err := io.ReadAll(a.stdin)
		if err != nil {
			return err
		}
		o.sql = string(b)
	}
	if strings.TrimSpace(o.sql) == "" {
		return usagef("no SQL given")
	}
	if len(o.params) > 0 && len(o.named) > 0 {
		return usagef("use --param or --named, not both")
	}
	req := s3g.QueryRequest{SQL: o.sql, MaxRows: o.maxRows}
	if len(o.params) > 0 {
		ps := make([]any, len(o.params))
		for i, p := range o.params {
			ps[i] = paramValue(p)
		}
		req.Params = ps
	}
	if len(o.named) > 0 {
		ps := map[string]any{}
		for _, kv := range o.named {
			k, v, ok := strings.Cut(kv, "=")
			if !ok {
				return usagef("--named %q: want NAME=VALUE", kv)
			}
			ps[k] = paramValue(v)
		}
		req.Params = ps
	}
	c, err := a.client()
	if err != nil {
		return err
	}
	if f := o.format.name(); f != "" {
		body, err := c.QueryStream(ctx, req, f)
		if err != nil {
			return err
		}
		defer body.Close()
		_, err = io.Copy(a.stdout, body)
		return err
	}
	res, err := c.Query(ctx, req)
	if err != nil {
		return err
	}
	cols := make([]string, len(res.Columns))
	for i, col := range res.Columns {
		cols[i] = col.Name
	}
	a.printer().rows(cols, res.Rows)
	if res.Truncated {
		fmt.Fprintf(a.stderr, "s3g: result cut at %d rows; use --max-rows or LIMIT\n", res.RowCount)
	}
	return nil
}

// postFilterFlags are the filters of posts ls and search.
type postFilterFlags struct {
	sections, tags, allTags []string
	since, until, sort      string
	fields                  []string
	limit                   int
	all                     bool
}

func (p *postFilterFlags) add(cmd *cobra.Command) {
	f := cmd.Flags()
	f.StringSliceVarP(&p.sections, "section", "s", nil, "only these sections (repeatable or comma-separated)")
	f.StringSliceVarP(&p.tags, "tag", "t", nil, "posts with any of these tags")
	f.StringSliceVar(&p.allTags, "all-tags", nil, "posts with all of these tags")
	f.StringVar(&p.since, "since", "", "on or after this date, YYYY-MM-DD")
	f.StringVar(&p.until, "until", "", "on or before this date, YYYY-MM-DD")
	f.StringVar(&p.sort, "sort", "", "-date, date, title, -title or relevance")
	f.StringSliceVar(&p.fields, "fields", nil, "fields to return (see `s3g posts ls --help`)")
	f.IntVarP(&p.limit, "limit", "l", 0, "posts per page, 1 to 100 (default 20)")
	f.BoolVarP(&p.all, "all", "a", false, "fetch every page")
}

func (p *postFilterFlags) filter(q string) s3g.PostFilter {
	f := s3g.PostFilter{Sections: p.sections, Since: p.since, Until: p.until, Q: q, Sort: p.sort, Fields: p.fields, Limit: p.limit}
	if len(p.tags) > 0 || len(p.allTags) > 0 {
		f.Tags = &s3g.TagFilter{Any: p.tags, All: p.allTags}
	}
	return f
}

// listPosts fetches posts and prints them with the given table columns.
func (a *app) listPosts(ctx context.Context, f s3g.PostFilter, all bool, format formatFlags, cols []string) error {
	c, err := a.client()
	if err != nil {
		return err
	}
	var items []json.RawMessage
	total := 0
	var next *string
	for {
		l, err := c.Posts(ctx, f)
		if err != nil {
			return err
		}
		items = append(items, l.Items...)
		total, next = l.Total, l.NextCursor
		if !all || next == nil {
			break
		}
		f.Cursor = *next
	}
	switch {
	case format.json:
		return writeJSON(a.stdout, items)
	case format.ndjson:
		for _, it := range items {
			fmt.Fprintln(a.stdout, string(it))
		}
		return nil
	}
	if len(f.Fields) > 0 {
		cols = f.Fields
	}
	pr := a.printer()
	rows := make([][]any, len(items))
	for i, it := range items {
		var m map[string]any
		dec := json.NewDecoder(strings.NewReader(string(it)))
		dec.UseNumber()
		dec.Decode(&m)
		row := make([]any, len(cols))
		for j, col := range cols {
			v := m[col]
			if s, ok := v.(string); ok && col == "snippet" {
				v = highlight(pr, s)
			}
			if l, ok := v.([]any); ok {
				parts := make([]string, len(l))
				for k, x := range l {
					parts[k] = fmt.Sprint(x)
				}
				v = strings.Join(parts, ", ")
			}
			row[j] = v
		}
		rows[i] = row
	}
	pr.rows(cols, rows)
	if next != nil && a.stdoutTTY {
		fmt.Fprintf(a.stderr, "%d of %d shown; --all for every page, or --limit\n", len(items), total)
	}
	return nil
}

// highlight turns the API's <mark> tags into bold, or brackets without
// color.
func highlight(p *printer, s string) string {
	open, close := "[", "]"
	if p.color {
		open, close = "\x1b[1;33m", "\x1b[0m"
	}
	return strings.NewReplacer("<mark>", open, "</mark>", close).Replace(s)
}

func (a *app) postsCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "posts", Short: "List and read posts"}
	var pf postFilterFlags
	var format formatFlags
	ls := &cobra.Command{
		Use:   "ls",
		Short: "List posts, newest first",
		Long: `List posts, newest first.

Fields: key, id, section, slug, path, title, date, tags, url,
description, word_count, body_md, body_html (and snippet, rank with a
search). --all-tags sends the filter with the HTTP QUERY method.`,
		Example: `  s3g posts ls --section til --since 2025-01-01
  s3g posts ls --tag go --all --json
  s3g posts ls --fields key,word_count --sort -date --limit 5`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			return a.listPosts(cmd.Context(), pf.filter(""), pf.all, format, []string{"key", "date", "title"})
		},
	}
	pf.add(ls)
	format.add(ls, false)

	var md, html, asJSON, open bool
	get := &cobra.Command{
		Use:   "get SECTION/SLUG | SLUG",
		Short: "Print one post",
		Long: `Print one post. A bare slug works when only one section uses it.

On a terminal the post is printed with a header; otherwise as Markdown.`,
		Example: `  s3g posts get posts/http-query-method
  s3g posts get http-query-method --html > post.html
  s3g posts get http-query-method --open`,
		Args:              cobra.ExactArgs(1),
		ValidArgsFunction: cobra.NoFileCompletions,
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			switch {
			case md:
				body, err := c.PostBody(ctx, args[0], s3g.MediaMarkdown)
				if err == nil {
					fmt.Fprintln(a.stdout, strings.TrimRight(body, "\n"))
				}
				return err
			case html:
				body, err := c.PostBody(ctx, args[0], s3g.MediaHTML)
				if err == nil {
					fmt.Fprint(a.stdout, body)
				}
				return err
			}
			p, err := c.Post(ctx, args[0])
			if err != nil {
				return err
			}
			switch {
			case asJSON:
				return writeJSON(a.stdout, p)
			case open:
				if p.URL == nil {
					return fmt.Errorf("post %s has no URL", p.Key)
				}
				return openBrowser(*p.URL)
			case !a.stdoutTTY:
				fmt.Fprintln(a.stdout, strings.TrimRight(p.BodyMD, "\n"))
				return nil
			}
			pr := a.printer()
			title := ""
			if p.Title != nil {
				title = *p.Title
			}
			fmt.Fprintln(a.stdout, pr.bold(termSafe(title)))
			pairs := [][2]string{{"key", p.Key}}
			if p.Date != nil {
				pairs = append(pairs, [2]string{"date", *p.Date})
			}
			if p.URL != nil {
				pairs = append(pairs, [2]string{"url", *p.URL})
			}
			if len(p.Tags) > 0 {
				pairs = append(pairs, [2]string{"tags", strings.Join(p.Tags, ", ")})
			}
			pairs = append(pairs, [2]string{"words", strconv.Itoa(p.WordCount)})
			pr.kv(pairs)
			fmt.Fprintln(a.stdout)
			fmt.Fprintln(a.stdout, termSafe(strings.TrimRight(p.BodyMD, "\n")))
			return nil
		},
	}
	gf := get.Flags()
	gf.BoolVar(&md, "md", false, "print the Markdown source")
	gf.BoolVar(&html, "html", false, "print the rendered HTML")
	gf.BoolVar(&asJSON, "json", false, "print JSON with all fields")
	gf.BoolVar(&open, "open", false, "open the post on the blog in a browser")
	get.MarkFlagsMutuallyExclusive("md", "html", "json", "open")
	cmd.AddCommand(ls, get)
	return cmd
}

func (a *app) searchCmd() *cobra.Command {
	var pf postFilterFlags
	var format formatFlags
	cmd := &cobra.Command{
		Use:   "search TEXT",
		Short: "Full-text search over titles, descriptions and bodies",
		Long: `Full-text search. Every word must match; end a word with * for a
prefix. Results are ranked by BM25. For FTS5 query syntax, use
s3g query with posts_fts MATCH.`,
		Example: `  s3g search "query method"
  s3g search sqlit* --section posts --limit 5`,
		Args: cobra.MinimumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			f := pf.filter(strings.Join(args, " "))
			if len(f.Fields) == 0 {
				f.Fields = []string{"key", "date", "title", "snippet"}
			}
			if f.Limit == 0 {
				f.Limit = 10
			}
			return a.listPosts(cmd.Context(), f, pf.all, format, nil)
		},
	}
	pf.add(cmd)
	format.add(cmd, false)
	return cmd
}

func (a *app) schemaCmd() *cobra.Command {
	var asJSON, sqlOnly bool
	cmd := &cobra.Command{
		Use:   "schema [TABLE]",
		Short: "Show tables, views and columns",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			s, err := c.Schema(cmd.Context())
			if err != nil {
				return err
			}
			tables := s.Tables
			if len(args) == 1 {
				tables = nil
				for _, t := range s.Tables {
					if t.Name == args[0] {
						tables = append(tables, t)
					}
				}
				if len(tables) == 0 {
					return &notFoundError{"no table or view " + strconv.Quote(args[0])}
				}
			}
			switch {
			case asJSON:
				s.Tables = tables
				return writeJSON(a.stdout, s)
			case sqlOnly:
				for _, t := range tables {
					fmt.Fprintln(a.stdout, t.SQL+";")
				}
				return nil
			}
			pr := a.printer()
			for i, t := range tables {
				if i > 0 {
					fmt.Fprintln(a.stdout)
				}
				fmt.Fprintf(a.stdout, "%s %s\n", pr.bold(t.Name), pr.dim("("+t.Type+")"))
				for _, col := range t.Columns {
					extra := ""
					if col.PK {
						extra = " primary key"
					} else if col.NotNull {
						extra = " not null"
					}
					fmt.Fprintf(a.stdout, "  %-12s %s%s\n", col.Name, strings.ToLower(col.Type), pr.dim(extra))
				}
			}
			if len(args) == 0 {
				fmt.Fprintf(a.stdout, "\n%s %s\n", pr.bold("functions"), strings.Join(s.Functions, ", "))
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	cmd.Flags().BoolVar(&sqlOnly, "sql", false, "print CREATE statements")
	return cmd
}

type notFoundError struct{ msg string }

func (e *notFoundError) Error() string { return e.msg }

func (a *app) statsCmd() *cobra.Command {
	var asJSON bool
	cmd := &cobra.Command{
		Use:   "stats",
		Short: "Show post counts, sections and posts per year",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			c, err := a.client()
			if err != nil {
				return err
			}
			ctx := cmd.Context()
			st, err := c.Stats(ctx)
			if err != nil {
				return err
			}
			secs, err := c.Sections(ctx)
			if err != nil {
				return err
			}
			if asJSON {
				return writeJSON(a.stdout, map[string]any{"stats": st, "sections": secs})
			}
			pr := a.printer()
			deref := func(s *string) string {
				if s == nil {
					return "-"
				}
				return *s
			}
			pr.kv([][2]string{
				{"posts", strconv.Itoa(st.Posts)},
				{"words", strconv.Itoa(st.Words)},
				{"sections", strconv.Itoa(st.Sections)},
				{"tags", strconv.Itoa(st.Tags)},
				{"first post", deref(st.FirstDate)},
				{"last post", deref(st.LastDate)},
				{"database", fmt.Sprintf("schema v%d, %.1f MB, etag %s", st.Database.SchemaVersion, float64(st.Database.SizeBytes)/1e6, st.Database.ETag)},
			})
			fmt.Fprintln(a.stdout)
			rows := make([][]any, len(secs))
			for i, s := range secs {
				rows[i] = []any{s.Section, s.Posts, deref(s.FirstDate), deref(s.LastDate)}
			}
			pr.rows([]string{"section", "posts", "first", "last"}, rows)
			fmt.Fprintln(a.stdout)
			max := 0
			for _, y := range st.ByYear {
				if y.Posts > max {
					max = y.Posts
				}
			}
			for _, y := range st.ByYear {
				bar := strings.Repeat("█", (y.Posts*40+max-1)/max)
				fmt.Fprintf(a.stdout, "%s %4d %s\n", y.Year, y.Posts, bar)
			}
			return nil
		},
	}
	cmd.Flags().BoolVar(&asJSON, "json", false, "print JSON")
	return cmd
}

func (a *app) renderCmd() *cobra.Command {
	var mode, title, desc, out, layout, post, file string
	var share, open bool
	cmd := &cobra.Command{
		Use:   "render [SQL]",
		Short: "Render a query result as an HTML page or share link",
		Long: `Render a query result the way the browser shell does. Rows with a
slug and no body are filled in from posts.

Prints the HTML page, or the share link with --share. Share links work
with https://s3g.meetgor.com/public/render.html and need no server.`,
		Example: `  s3g render "SELECT slug, section FROM posts WHERE section = 'til' LIMIT 5" --share
  s3g render -f query.sql --title "TIL" -o til.html
  s3g render "SELECT * FROM posts WHERE slug = 'http-query-method'" --mode post --open`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			req := s3g.RenderRequest{Mode: mode}
			switch {
			case len(args) == 1 && args[0] != "-":
				req.SQL = args[0]
			case file != "":
				b, err := os.ReadFile(file)
				if err != nil {
					return usageError{err}
				}
				req.SQL = string(b)
			default:
				b, err := io.ReadAll(a.stdin)
				if err != nil {
					return err
				}
				req.SQL = string(b)
			}
			if title != "" || desc != "" {
				req.Vars = &s3g.RenderVars{Title: title, Description: desc}
			}
			if layout != "" || post != "" {
				req.Templates = &s3g.RenderTemplates{}
				for _, t := range []struct {
					path string
					dst  *string
				}{{layout, &req.Templates.Layout}, {post, &req.Templates.Post}} {
					if t.path == "" {
						continue
					}
					b, err := os.ReadFile(t.path)
					if err != nil {
						return usageError{err}
					}
					*t.dst = string(b)
				}
			}
			c, err := a.client()
			if err != nil {
				return err
			}
			res, err := c.Render(cmd.Context(), req)
			if err != nil {
				return err
			}
			if open {
				if err := openBrowser(res.ShareURL); err != nil {
					return err
				}
			}
			if share {
				fmt.Fprintln(a.stdout, res.ShareURL)
				return nil
			}
			if out != "" {
				return os.WriteFile(out, []byte(res.HTML), 0o644)
			}
			if !open {
				fmt.Fprint(a.stdout, res.HTML)
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVarP(&file, "file", "f", "", "read SQL from this file")
	f.StringVar(&mode, "mode", "auto", "auto, list or post")
	f.StringVar(&title, "title", "", "page title")
	f.StringVar(&desc, "description", "", "description for rows without one")
	f.StringVar(&layout, "layout", "", "layout template file ({{title}}, {{body}})")
	f.StringVar(&post, "post-template", "", "post template file ({{title}}, {{date}}, {{description}}, {{content}})")
	f.BoolVar(&share, "share", false, "print the share link instead of HTML")
	f.BoolVar(&open, "open", false, "open the share link in a browser")
	f.StringVarP(&out, "output", "o", "", "write the HTML to this file")
	return cmd
}

func (a *app) pullCmd() *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "pull",
		Short: "Download the database for offline use",
		Long: `Download the SQLite database to $XDG_DATA_HOME/s3g/s3g.db (or --db).
Later commands with --offline use it with no network. Runs again only
download when the file changed (ETag).`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			dest := a.cfg.DB
			if a.flagDB != "" {
				dest = a.flagDB
			}
			if a.flagURL != "" {
				a.cfg.URL = a.flagURL
			}
			a.offline, a.cfg.Offline, a.flagDB = false, false, ""
			c, err := a.client()
			if err != nil {
				return err
			}
			etagFile := dest + ".etag"
			etag := ""
			if b, err := os.ReadFile(etagFile); err == nil && !force {
				if _, err := os.Stat(dest); err == nil {
					etag = strings.TrimSpace(string(b))
				}
			}
			if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
				return err
			}
			tmp, err := os.CreateTemp(filepath.Dir(dest), ".s3g-*.db")
			if err != nil {
				return err
			}
			defer os.Remove(tmp.Name())
			start := time.Now()
			newTag, same, err := c.DownloadDB(cmd.Context(), tmp, etag)
			if cerr := tmp.Close(); err == nil {
				err = cerr
			}
			if err != nil {
				return err
			}
			if same {
				fmt.Fprintf(a.stdout, "%s is up to date (%s)\n", dest, etag)
				return nil
			}
			db, err := blogdb.Open(tmp.Name())
			if err != nil {
				return fmt.Errorf("downloaded file is not a usable database: %w", err)
			}
			size := db.Size
			db.Close()
			if err := os.Rename(tmp.Name(), dest); err != nil {
				return err
			}
			os.WriteFile(etagFile, []byte(newTag+"\n"), 0o644)
			fmt.Fprintf(a.stdout, "pulled %s (%.1f MB, %s) in %s\n", dest, float64(size)/1e6, newTag, time.Since(start).Round(time.Millisecond))
			return nil
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "download even if unchanged")
	return cmd
}

func (a *app) serveCmd() *cobra.Command {
	var addr, posts string
	var quiet bool
	cmd := &cobra.Command{
		Use:   "serve",
		Short: "Run the API locally",
		Long: `Run the s3g API on a local port, over --db (default: the pulled
database) or a database built from --posts.`,
		Example: `  s3g serve --posts data/posts.json
  s3g serve --db data/s3g.db --addr 127.0.0.1:9000`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			var db *blogdb.DB
			var err error
			if posts != "" {
				// Not a shared /tmp/s3g: another local user could create
				// it first and plant the database (its name is a hash of
				// the public posts.json) or a symlink.
				var dir string
				if dir, err = servePostsDir(); err != nil {
					return err
				}
				db, err = blogdb.OpenFromPosts(cmd.Context(), posts, dir)
			} else {
				path := a.cfg.DB
				if a.flagDB != "" {
					path = a.flagDB
				}
				db, err = blogdb.Open(path)
			}
			if err != nil {
				return err
			}
			defer db.Close()
			opt := api.Options{}
			if !quiet {
				opt.Logger = log.New(a.stderr, "", log.LstdFlags)
			}
			srv, err := api.New(db, opt)
			if err != nil {
				return err
			}
			hs := &http.Server{Addr: addr, Handler: srv, ReadHeaderTimeout: 10 * time.Second}
			go func() {
				<-cmd.Context().Done()
				ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
				defer cancel()
				hs.Shutdown(ctx)
			}()
			fmt.Fprintf(a.stderr, "s3g: serving %s on http://%s\n", db.Path, addr)
			if err := hs.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
				return err
			}
			return nil
		},
	}
	f := cmd.Flags()
	f.StringVar(&addr, "addr", "127.0.0.1:8080", "listen address")
	f.StringVar(&posts, "posts", "", "build the database from this posts.json")
	f.BoolVarP(&quiet, "quiet", "q", false, "do not log requests")
	return cmd
}

func (a *app) dbCmd() *cobra.Command {
	cmd := &cobra.Command{Use: "db", Short: "Build the database file"}
	var posts, out string
	build := &cobra.Command{
		Use:   "build",
		Short: "Build s3g.db from posts.json",
		Long:  "Build the SQLite database from posts.json. The same input gives the same bytes.",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			start := time.Now()
			if err := blogdb.BuildFile(cmd.Context(), posts, out); err != nil {
				return err
			}
			db, err := blogdb.Open(out)
			if err != nil {
				return err
			}
			defer db.Close()
			var n int
			db.SQL.QueryRow("SELECT COUNT(*) FROM posts").Scan(&n)
			fmt.Fprintf(a.stdout, "built %s: %d posts, %.1f MB, etag %s, %s\n", out, n, float64(db.Size)/1e6, db.ETag, time.Since(start).Round(time.Millisecond))
			return nil
		},
	}
	build.Flags().StringVar(&posts, "posts", "data/posts.json", "input posts.json")
	build.Flags().StringVarP(&out, "output", "o", "data/s3g.db", "output database")
	cmd.AddCommand(build)
	return cmd
}

// servePostsDir is a private directory for databases built by serve --posts.
func servePostsDir() (string, error) {
	base, err := os.UserCacheDir()
	if err != nil {
		return os.MkdirTemp("", "s3g-serve-")
	}
	dir := filepath.Join(base, "s3g", "serve")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", err
	}
	return dir, nil
}

// openBrowser opens an http or https URL. The URL comes from the server
// (a share link, a post's url), so anything else (file:, a path, an
// option) is refused: on Windows FileProtocolHandler runs a local path.
func openBrowser(url string) error {
	u, err := neturl.Parse(url)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return fmt.Errorf("not opening %q: only http and https links are opened", termSafe(url))
	}
	url = u.String()
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	default:
		cmd = exec.Command("xdg-open", url)
	}
	return cmd.Start()
}
