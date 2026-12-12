package main

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
	"unicode"

	"github.com/peterh/liner"
	"github.com/spf13/cobra"
)

var sqlKeywords = strings.Fields(`SELECT FROM WHERE AND OR NOT NULL IS IN LIKE GLOB BETWEEN
	ORDER BY GROUP HAVING LIMIT OFFSET AS JOIN LEFT INNER CROSS ON USING DISTINCT
	UNION ALL EXCEPT INTERSECT WITH RECURSIVE CASE WHEN THEN ELSE END ASC DESC
	COUNT SUM AVG MIN MAX EXPLAIN QUERY PLAN MATCH VALUES EXISTS CAST COALESCE
	json_extract json_each length lower upper substr strftime date markdown
	bm25 snippet highlight`)

// lineReader reads input lines: liner on a terminal, plain lines otherwise.
type lineReader interface {
	Prompt(string) (string, error)
	AppendHistory(string)
	Close() error
}

type plainReader struct{ sc *bufio.Scanner }

func (r plainReader) Prompt(string) (string, error) {
	if r.sc.Scan() {
		return r.sc.Text(), nil
	}
	if err := r.sc.Err(); err != nil {
		return "", err
	}
	return "", io.EOF
}
func (plainReader) AppendHistory(string) {}
func (plainReader) Close() error         { return nil }

type linerReader struct {
	*liner.State
	history string
}

func (l linerReader) Close() error {
	if l.history != "" {
		// History holds every query typed; keep it private.
		if f, err := os.OpenFile(l.history, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o600); err == nil {
			f.Chmod(0o600)
			l.WriteHistory(f)
			f.Close()
		}
	}
	return l.State.Close()
}

func (a *app) shellCmd() *cobra.Command {
	return &cobra.Command{
		Use:   "shell",
		Short: "Interactive SQL shell (the default on a terminal)",
		Long: `Interactive SQL shell. End a statement with ";". Tab completes keywords,
tables and columns. History is kept in $XDG_STATE_HOME/s3g/history.
Type .help for commands.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error { return a.shell(cmd.Context()) },
	}
}

// completer returns tab completion over keywords and schema names.
func (a *app) completer(ctx context.Context) liner.WordCompleter {
	var words []string
	loaded := false
	return func(line string, pos int) (string, []string, string) {
		if !loaded {
			loaded = true
			words = append(words, sqlKeywords...)
			if c, err := a.client(); err == nil {
				if s, err := c.Schema(ctx); err == nil {
					seen := map[string]bool{}
					for _, t := range s.Tables {
						words = append(words, t.Name)
						for _, col := range t.Columns {
							if !seen[col.Name] {
								seen[col.Name] = true
								words = append(words, col.Name)
							}
						}
					}
				}
			}
			sort.Strings(words)
		}
		start := pos
		for start > 0 {
			r := rune(line[start-1])
			if !unicode.IsLetter(r) && !unicode.IsDigit(r) && r != '_' && r != '.' {
				break
			}
			start--
		}
		head, word, tail := line[:start], line[start:pos], line[pos:]
		if word == "" {
			return head, nil, tail
		}
		var out []string
		lower := strings.ToLower(word)
		for _, w := range words {
			if strings.HasPrefix(strings.ToLower(w), lower) {
				if unicode.IsLower(rune(word[0])) && strings.ToUpper(w) == w {
					w = strings.ToLower(w)
				}
				out = append(out, w)
			}
		}
		return head, out, tail
	}
}

func (a *app) shell(ctx context.Context) error {
	var in lineReader
	if a.stdinTTY {
		l := liner.NewLiner()
		l.SetCtrlCAborts(true)
		l.SetTabCompletionStyle(liner.TabPrints)
		l.SetWordCompleter(a.completer(ctx))
		hist := filepath.Join(stateDir(a.getenv), "history")
		if err := os.MkdirAll(filepath.Dir(hist), 0o755); err == nil {
			if f, err := os.Open(hist); err == nil {
				l.ReadHistory(f)
				f.Close()
			}
		} else {
			hist = ""
		}
		in = linerReader{l, hist}
		mode := "online: " + a.cfg.URL
		if a.offline || a.cfg.Offline || a.flagDB != "" {
			mode = "offline"
		}
		fmt.Fprintf(a.stdout, "s3g %s (%s). End statements with \";\". Type .help for help.\n", version, mode)
	} else {
		sc := bufio.NewScanner(a.stdin)
		sc.Buffer(make([]byte, 64<<10), 1<<20)
		in = plainReader{sc}
	}
	defer in.Close()

	format := formatFlags{}
	timer := false
	var buf []string
	for {
		prompt := "s3g> "
		if len(buf) > 0 {
			prompt = "  -> "
		}
		line, err := in.Prompt(prompt)
		if errors.Is(err, liner.ErrPromptAborted) {
			buf = nil
			continue
		}
		if err == io.EOF {
			if a.stdinTTY {
				fmt.Fprintln(a.stdout)
			}
			if len(buf) > 0 { // run an unterminated last statement
				return a.shellRun(ctx, strings.Join(buf, "\n"), format, timer)
			}
			return nil
		}
		if err != nil {
			return err
		}
		trimmed := strings.TrimSpace(line)
		if len(buf) == 0 && (strings.HasPrefix(trimmed, ".") || strings.HasPrefix(trimmed, `\`)) {
			in.AppendHistory(trimmed)
			done, err := a.meta(ctx, trimmed, &format, &timer)
			if err != nil {
				a.exitCode(err)
			}
			if done {
				return nil
			}
			continue
		}
		if trimmed == "" && len(buf) == 0 {
			continue
		}
		buf = append(buf, line)
		if strings.HasSuffix(trimmed, ";") {
			stmt := strings.Join(buf, "\n")
			buf = nil
			in.AppendHistory(strings.Join(strings.Fields(stmt), " "))
			if err := a.shellRun(ctx, stmt, format, timer); err != nil {
				a.exitCode(err)
			}
		}
	}
}

func (a *app) shellRun(ctx context.Context, sql string, format formatFlags, timer bool) error {
	start := time.Now()
	err := a.runQuery(ctx, queryOpts{sql: sql, format: format})
	if err == nil && timer {
		fmt.Fprintf(a.stdout, "%s\n", a.printer().dim(fmt.Sprintf("Time: %.1f ms", float64(time.Since(start).Microseconds())/1000)))
	}
	return err
}

// meta runs a dot command. It returns true to leave the shell.
func (a *app) meta(ctx context.Context, line string, format *formatFlags, timer *bool) (bool, error) {
	fields := strings.Fields(line)
	cmd, args := fields[0], fields[1:]
	switch cmd {
	case ".quit", ".exit", `\q`:
		return true, nil
	case ".help", `\?`:
		fmt.Fprint(a.stdout, `.tables              list tables and views
.schema [TABLE]      show columns
.mode [table|json|csv|ndjson]
.timer [on|off]      show query time
.quit                leave (or Ctrl-D)
SQL ends with ";". Ctrl-C clears the current statement.
`)
	case ".tables", `\dt`:
		return false, a.runQuery(ctx, queryOpts{sql: `SELECT name, type FROM sqlite_schema
			WHERE type IN ('table', 'view') AND name NOT LIKE 'sqlite_%' AND name NOT LIKE 'posts_fts_%' ORDER BY name`})
	case ".schema", `\d`:
		c := a.schemaCmd()
		c.SetContext(ctx)
		return false, c.RunE(c, args)
	case ".mode":
		if len(args) == 0 {
			m := format.name()
			if m == "" {
				m = "table"
			}
			fmt.Fprintln(a.stdout, m)
			return false, nil
		}
		*format = formatFlags{}
		switch args[0] {
		case "table":
		case "json":
			format.json = true
		case "csv":
			format.csv = true
		case "ndjson":
			format.ndjson = true
		default:
			return false, usagef("unknown mode %q", args[0])
		}
	case ".timer":
		*timer = len(args) == 0 || args[0] == "on"
	default:
		return false, usagef("unknown command %s; try .help", cmd)
	}
	return false, nil
}
