package render

import "testing"

// Vectors from lz-string 1.5.0 compressToEncodedURIComponent in Node.
func TestCompressMatchesLZString(t *testing.T) {
	for _, c := range [][2]string{
		{"", "Q"},
		{"a", "IZA"},
		{"hello world", "BYUwNmD2AEDukCcwBMg"},
		{"aaaaaaaaaaaaaaaaaaaaaaaa", "IY18aQ"},
		{`{"sql":"SELECT slug, title FROM posts LIMIT 2;","columns":["slug","title"],"rows":[["a","Ünïcödé — 日本語 😀"]],"mode":"auto","vars":{},"templates":{},"error":"","version":1}`,
			"N4IgzgjgNiBcIGUCiAZJBhAKgAjFArgOYA02ALgJZlQCm2AYgEoDyAstgA4D2YZY2KAJKtBOAEwBuEMRABjLgQC2AOzBwA2uAKFpIStRogAujIBOXAO5rY6zQENdAHeUB72QDeAJgEvsgFAJsQFPTQBpzQDyo7EBeDcAAPeMTEEUuT0N4O3wyLl0ANztTa2AAXxkyGkUOKDtivMKQGlNzUzgQLNqwCi5lOABGfKA"},
	} {
		if got := CompressToEncodedURIComponent(c[0]); got != c[1] {
			t.Errorf("compress(%q) = %q, want %q", c[0], got, c[1])
		}
	}
}
