package api

import (
	"encoding/json"
	"fmt"
	"io"
	"mime"
	"net/http"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/Mr-Destructive/sqlite-static-site-generator/pkg/s3g"
	"gopkg.in/yaml.v3"
)

// spec is pkg/s3g/openapi.yaml, decoded. The checker below validates every
// response the tests receive against it, and records which operations
// and status codes were exercised.
type spec struct {
	doc  map[string]any
	mu   sync.Mutex
	seen map[string]bool
}

func loadSpec(t *testing.T) *spec {
	t.Helper()
	var doc map[string]any
	if err := yaml.Unmarshal(s3g.OpenAPIYAML, &doc); err != nil {
		t.Fatal(err)
	}
	if doc["openapi"] != "3.2.0" {
		t.Fatalf("openapi = %v", doc["openapi"])
	}
	return &spec{doc: doc, seen: map[string]bool{}}
}

func (s *spec) resolve(node any) map[string]any {
	m, _ := node.(map[string]any)
	for m != nil {
		ref, ok := m["$ref"].(string)
		if !ok {
			return m
		}
		var cur any = s.doc
		for _, p := range strings.Split(strings.TrimPrefix(ref, "#/"), "/") {
			cur = cur.(map[string]any)[p]
		}
		m, _ = cur.(map[string]any)
	}
	return m
}

var paramSeg = regexp.MustCompile(`^\{.+\}$`)

// operation finds the spec operation for a request path and method.
func (s *spec) operation(path, method string) (string, map[string]any) {
	paths := s.doc["paths"].(map[string]any)
	segs := strings.Split(strings.Trim(path, "/"), "/")
	var best string
	bestLit := -1
	for tmpl := range paths {
		ts := strings.Split(strings.Trim(tmpl, "/"), "/")
		if len(ts) != len(segs) {
			continue
		}
		lit, ok := 0, true
		for i := range ts {
			if paramSeg.MatchString(ts[i]) {
				continue
			}
			if ts[i] != segs[i] {
				ok = false
				break
			}
			lit++
		}
		if ok && lit > bestLit {
			best, bestLit = tmpl, lit
		}
	}
	if best == "" {
		return "", nil
	}
	m := strings.ToLower(method)
	if m == "head" {
		m = "get"
	}
	op, _ := paths[best].(map[string]any)[m].(map[string]any)
	return best, op
}

// check validates one response against the spec.
func (s *spec) check(t *testing.T, method, path string, resp *http.Response, body []byte) {
	t.Helper()
	tmpl, op := s.operation(path, method)
	if op == nil && (resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed) {
		if resp.Header.Get("Content-Type") != s3g.MediaProblem {
			t.Errorf("%s %s: %d is not problem+json", method, path, resp.StatusCode)
		}
		return
	}
	if op == nil {
		t.Errorf("%s %s: no operation in spec", method, path)
		return
	}
	code := strconv.Itoa(resp.StatusCode)
	s.mu.Lock()
	s.seen[method+" "+tmpl+" "+code] = true
	s.mu.Unlock()
	responses := op["responses"].(map[string]any)
	r := s.resolve(responses[code])
	if r == nil {
		if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
			return // generic router responses
		}
		t.Errorf("%s %s: status %d not documented", method, tmpl, resp.StatusCode)
		return
	}
	hdrs, _ := r["headers"].(map[string]any)
	for name := range hdrs {
		if name == "Accept-Query" || name == "Allow" {
			if resp.Header.Get(name) == "" {
				t.Errorf("%s %s %d: missing documented header %s", method, tmpl, resp.StatusCode, name)
			}
		}
	}
	content, _ := r["content"].(map[string]any)
	if len(content) == 0 || method == http.MethodHead || resp.StatusCode == http.StatusNotModified {
		return
	}
	mt, _, _ := mime.ParseMediaType(resp.Header.Get("Content-Type"))
	media, ok := content[mt].(map[string]any)
	if !ok {
		t.Errorf("%s %s %d: content type %q not documented", method, tmpl, resp.StatusCode, mt)
		return
	}
	if !strings.Contains(mt, "json") || mt == s3g.MediaNDJSON {
		return
	}
	var v any
	dec := json.NewDecoder(strings.NewReader(string(body)))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		t.Errorf("%s %s: body is not JSON: %v", method, tmpl, err)
		return
	}
	for _, e := range s.validate(media["schema"], v, "$") {
		t.Errorf("%s %s %d: %s", method, tmpl, resp.StatusCode, e)
	}
}

// validate checks v against the JSON Schema subset the spec uses.
func (s *spec) validate(node, v any, at string) []string {
	sch := s.resolve(node)
	if sch == nil {
		return nil
	}
	var errs []string
	for _, sub := range asList(sch["allOf"]) {
		errs = append(errs, s.validate(sub, v, at)...)
	}
	if t, ok := sch["type"]; ok {
		types := []string{}
		for _, x := range asList(t) {
			types = append(types, x.(string))
		}
		if s, ok := t.(string); ok {
			types = []string{s}
		}
		if !typeOK(types, v) {
			return append(errs, fmt.Sprintf("%s: %v is not %v", at, short(v), types))
		}
	}
	if enum := asList(sch["enum"]); enum != nil {
		found := false
		for _, e := range enum {
			if fmt.Sprint(e) == fmt.Sprint(v) {
				found = true
			}
		}
		if !found {
			errs = append(errs, fmt.Sprintf("%s: %v not in %v", at, v, enum))
		}
	}
	if c, ok := sch["const"]; ok && fmt.Sprint(c) != fmt.Sprint(v) {
		errs = append(errs, fmt.Sprintf("%s: %v != const %v", at, v, c))
	}
	switch x := v.(type) {
	case map[string]any:
		props, _ := sch["properties"].(map[string]any)
		for _, r := range asList(sch["required"]) {
			if _, ok := x[r.(string)]; !ok {
				errs = append(errs, fmt.Sprintf("%s: missing required %q", at, r))
			}
		}
		keys := make([]string, 0, len(x))
		for k := range x {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if p, ok := props[k]; ok {
				errs = append(errs, s.validate(p, x[k], at+"."+k)...)
			} else if sch["additionalProperties"] == false {
				errs = append(errs, fmt.Sprintf("%s: unexpected property %q", at, k))
			}
		}
	case []any:
		if items, ok := sch["items"]; ok {
			for i, e := range x {
				errs = append(errs, s.validate(items, e, fmt.Sprintf("%s[%d]", at, i))...)
			}
		}
	}
	return errs
}

func asList(v any) []any {
	l, _ := v.([]any)
	return l
}

func short(v any) string {
	s := fmt.Sprint(v)
	if len(s) > 60 {
		s = s[:60] + "..."
	}
	return s
}

func typeOK(types []string, v any) bool {
	for _, t := range types {
		switch x := v.(type) {
		case nil:
			if t == "null" {
				return true
			}
		case string:
			if t == "string" {
				return true
			}
		case bool:
			if t == "boolean" {
				return true
			}
		case json.Number:
			if t == "number" {
				return true
			}
			if _, err := x.Int64(); err == nil && t == "integer" {
				return true
			}
		case map[string]any:
			if t == "object" {
				return true
			}
		case []any:
			if t == "array" {
				return true
			}
		}
	}
	return false
}

// readAll is io.ReadAll that fails the test on error.
func readAll(t *testing.T, r io.Reader) []byte {
	t.Helper()
	b, err := io.ReadAll(r)
	if err != nil {
		t.Fatal(err)
	}
	return b
}
