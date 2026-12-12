package main

import (
	"bytes"
	"os"
	"strings"
	"testing"
)

func TestOpenBrowserRefusesNonHTTP(t *testing.T) {
	for _, u := range []string{
		"file:///etc/passwd",
		`C:\Windows\System32\calc.exe`,
		"/usr/bin/xterm",
		"--help",
		"javascript:alert(1)",
		"smb://host/share",
		"https:///no-host",
	} {
		if err := openBrowser(u); err == nil {
			t.Errorf("openBrowser(%q) = nil, want refusal", u)
		}
	}
}

// Server data must not reach the terminal as escape sequences.
func TestTerminalOutputDropsControls(t *testing.T) {
	evil := "a\x1b]52;c;cHduZWQ=\x07b\x1b[2J\rc\u009bd"
	if got := termSafe(evil); got != "a]52;c;cHduZWQ=b[2Jcd" {
		t.Fatalf("termSafe = %q", got)
	}
	if got := termSafe("line 1\n\tline 2 é"); got != "line 1\n\tline 2 é" {
		t.Fatalf("termSafe changed plain text: %q", got)
	}
	var buf bytes.Buffer
	p := &printer{w: &buf, tty: true}
	p.rows([]string{"t\x1b[31m"}, [][]any{{evil}})
	p.kv([][2]string{{"title", evil}})
	if strings.ContainsAny(buf.String(), "\x1b\x07\r") {
		t.Fatalf("escape sequences in terminal output: %q", buf.String())
	}
}

func TestServePostsDirIsPrivate(t *testing.T) {
	t.Setenv("XDG_CACHE_HOME", t.TempDir())
	t.Setenv("HOME", t.TempDir())
	dir, err := servePostsDir()
	if err != nil {
		t.Fatal(err)
	}
	if strings.HasPrefix(dir, os.TempDir()+string(os.PathSeparator)+"s3g") {
		t.Fatalf("shared temp dir %s", dir)
	}
	st, err := os.Stat(dir)
	if err != nil || st.Mode().Perm() != 0o700 {
		t.Fatalf("%s: %v %v", dir, st.Mode(), err)
	}
}
