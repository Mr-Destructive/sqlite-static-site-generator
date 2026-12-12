package blogdb

import (
	"bytes"
	"database/sql/driver"
	"fmt"

	"github.com/yuin/goldmark"
	"github.com/yuin/goldmark/extension"
	"modernc.org/sqlite"
)

var md = goldmark.New(goldmark.WithExtensions(extension.GFM))

// Markdown renders CommonMark (with GFM tables, strikethrough and
// autolinks) to HTML. Raw HTML in the source is omitted.
func Markdown(src string) string {
	var buf bytes.Buffer
	if err := md.Convert([]byte(src), &buf); err != nil {
		return ""
	}
	return buf.String()
}

func init() {
	// markdown(text): same name as the C extension and the browser shell.
	sqlite.MustRegisterDeterministicScalarFunction("markdown", 1,
		func(_ *sqlite.FunctionContext, args []driver.Value) (driver.Value, error) {
			switch v := args[0].(type) {
			case nil:
				return nil, nil
			case string:
				return Markdown(v), nil
			case []byte:
				return Markdown(string(v)), nil
			default:
				return Markdown(fmt.Sprint(v)), nil
			}
		})
}
