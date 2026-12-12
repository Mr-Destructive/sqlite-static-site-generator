package api

import (
	"net/url"
	"strings"
	"testing"
)

// A caller controls every byte of a rendered page (html column, templates).
// The page must not be able to run script on the API origin.
func TestRenderedHTMLIsSandboxed(t *testing.T) {
	e := newEnv(t)
	xss := `SELECT '<img src=x onerror=alert(document.domain)>' AS html`
	resp, body := e.do(t, "GET", "/v1/render?sql="+url.QueryEscape(xss), map[string]string{"Accept": "text/html,*/*;q=0.8"}, "")
	wantStatus(t, resp, body, 200)
	if !strings.Contains(string(body), "onerror=") {
		t.Fatalf("expected the raw html column in the page: %s", body)
	}
	csp := resp.Header.Get("Content-Security-Policy")
	if !strings.HasPrefix(csp, "sandbox") || strings.Contains(csp, "allow-scripts") ||
		strings.Contains(csp, "allow-same-origin") || !strings.Contains(csp, "default-src 'none'") {
		t.Fatalf("render page CSP %q does not sandbox scripts", csp)
	}
	if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("render page without nosniff")
	}

	resp, body = e.do(t, "GET", "/v1/posts/posts/post-00", map[string]string{"Accept": "text/html"}, "")
	wantStatus(t, resp, body, 200)
	if !strings.HasPrefix(resp.Header.Get("Content-Security-Policy"), "sandbox") {
		t.Fatal("post HTML without sandbox CSP")
	}

	for _, target := range []string{"/v1/query?format=csv&sql=" + url.QueryEscape("SELECT '<script>alert(1)</script>'"), "/nope"} {
		resp, body = e.do(t, "GET", target, nil, "")
		if resp.Header.Get("X-Content-Type-Options") != "nosniff" {
			t.Fatalf("%s: no nosniff", target)
		}
	}
}
