package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"

	"github.com/mattn/go-runewidth"
)

// printer writes human output: aligned tables on a terminal, tab-separated
// values when piped.
type printer struct {
	w     io.Writer
	tty   bool
	color bool
	width int // terminal columns, 0 if unknown
}

func (p *printer) style(code, s string) string {
	if !p.color {
		return s
	}
	return "\x1b[" + code + "m" + s + "\x1b[0m"
}

func (p *printer) bold(s string) string { return p.style("1", s) }
func (p *printer) dim(s string) string  { return p.style("2", s) }

// termSafe drops control characters (ESC, CSI, OSC, BEL, CR, ...) from
// text that came from the server or the database, so a post title or a
// query result cannot move the cursor, retitle the window, write the
// clipboard or fake output. Newlines and tabs are kept.
func termSafe(s string) string {
	clean := true
	for _, r := range s {
		if isControl(r) {
			clean = false
			break
		}
	}
	if clean {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		if !isControl(r) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

func isControl(r rune) bool {
	return r < 0x20 && r != '\n' && r != '\t' || r == 0x7f || r >= 0x80 && r <= 0x9f
}

// cellString formats one value for display.
func cellString(v any) (string, bool) {
	switch x := v.(type) {
	case nil:
		return "NULL", true
	case string:
		return x, false
	case json.Number:
		return x.String(), false
	case float64:
		return fmt.Sprint(x), false
	case []string:
		return strings.Join(x, ", "), false
	default:
		return fmt.Sprint(x), false
	}
}

// rows prints a result set: a table on a terminal, TSV otherwise.
func (p *printer) rows(cols []string, rows [][]any) {
	if !p.tty {
		p.tsv(cols, rows)
		return
	}
	p.table(cols, rows)
	n := len(rows)
	word := "rows"
	if n == 1 {
		word = "row"
	}
	fmt.Fprintln(p.w, p.dim(fmt.Sprintf("(%d %s)", n, word)))
}

func tsvEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, "\t", `\t`, "\n", `\n`, "\r", `\r`).Replace(s)
}

func (p *printer) tsv(cols []string, rows [][]any) {
	fmt.Fprintln(p.w, strings.Join(cols, "\t"))
	for _, r := range rows {
		cells := make([]string, len(r))
		for i, v := range r {
			if v == nil {
				continue // empty for NULL
			}
			s, _ := cellString(v)
			cells[i] = tsvEscape(s)
		}
		fmt.Fprintln(p.w, strings.Join(cells, "\t"))
	}
}

func (p *printer) table(cols []string, rows [][]any) {
	cols = append([]string(nil), cols...)
	text := make([][]string, len(rows))
	null := make([][]bool, len(rows))
	widths := make([]int, len(cols))
	for i, c := range cols {
		cols[i] = termSafe(strings.Join(strings.Fields(c), " "))
		widths[i] = runewidth.StringWidth(cols[i])
	}
	for i, r := range rows {
		text[i] = make([]string, len(r))
		null[i] = make([]bool, len(r))
		for j, v := range r {
			s, isNull := cellString(v)
			s = termSafe(strings.Join(strings.Fields(s), " ")) // one line per row
			text[i][j], null[i][j] = s, isNull
			if w := runewidth.StringWidth(s); j < len(widths) && w > widths[j] {
				widths[j] = w
			}
		}
	}
	// Shrink the widest columns until the table fits the terminal.
	if p.width > 0 {
		avail := p.width - 3*(len(cols)-1)
		for {
			total, widest := 0, 0
			for i, w := range widths {
				total += w
				if w > widths[widest] {
					widest = i
				}
			}
			if total <= avail || widths[widest] <= 8 {
				break
			}
			widths[widest]--
		}
	}
	cell := func(s string, w int) string {
		if runewidth.StringWidth(s) > w {
			s = runewidth.Truncate(s, w, "…")
		}
		return runewidth.FillRight(s, w)
	}
	head := make([]string, len(cols))
	rule := make([]string, len(cols))
	for i, c := range cols {
		head[i] = p.bold(cell(c, widths[i]))
		rule[i] = strings.Repeat("─", widths[i])
	}
	fmt.Fprintln(p.w, strings.TrimRight(strings.Join(head, " │ "), " "))
	fmt.Fprintln(p.w, strings.Join(rule, "─┼─"))
	for i := range text {
		line := make([]string, len(text[i]))
		for j, s := range text[i] {
			c := cell(s, widths[j])
			if null[i][j] {
				c = p.dim(c)
			}
			line[j] = c
		}
		fmt.Fprintln(p.w, strings.TrimRight(strings.Join(line, " │ "), " "))
	}
}

// kv prints aligned key: value lines.
func (p *printer) kv(pairs [][2]string) {
	w := 0
	for _, kv := range pairs {
		if l := runewidth.StringWidth(kv[0]); l > w {
			w = l
		}
	}
	for _, kv := range pairs {
		fmt.Fprintf(p.w, "%s  %s\n", p.bold(runewidth.FillRight(kv[0], w)), termSafe(kv[1]))
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
