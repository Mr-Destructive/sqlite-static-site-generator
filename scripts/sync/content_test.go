package main

import (
	"testing"
	"time"

	"github.com/mmcdole/gofeed"
)

func TestRssContentByLink(t *testing.T) {
	raw := []byte(`<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <item>
      <title>Techstructive Weekly #88</title>
      <link>https://www.meetgor.com/newsletter/techstructive-weekly-88</link>
      <description>Short excerpt</description>
      <content>Full newsletter body</content>
    </item>
  </channel>
</rss>`)

	content := rssContentByLink(raw)
	got, ok := content["https://www.meetgor.com/newsletter/techstructive-weekly-88"]
	if !ok {
		t.Fatalf("expected content for newsletter link")
	}
	if got != "Full newsletter body" {
		t.Fatalf("content = %q, want %q", got, "Full newsletter body")
	}
}

func TestParseFeedItemZeroDate(t *testing.T) {
	zero := time.Time{}
	day := time.Date(2025, 3, 4, 10, 0, 0, 0, time.UTC)
	for _, c := range []struct {
		when *time.Time
		want string
	}{{nil, ""}, {&zero, ""}, {&day, "2025-03-04"}} {
		p, ok := parseFeedItem(&gofeed.Item{Link: "https://www.meetgor.com/til/x", Title: "X", PublishedParsed: c.when}, "")
		if !ok || p.Date != c.want {
			t.Errorf("date = %q, want %q", p.Date, c.want)
		}
	}
}
