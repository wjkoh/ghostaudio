package opml

import (
	"strings"
	"testing"
)

func TestParseOPMLNestedAndDeduplicated(t *testing.T) {
	raw := `<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <body>
    <outline text="feeds">
      <outline type="rss" text="Systems Podcast" title="Systems Podcast" xmlUrl="https://example.com/sys.xml" htmlUrl="https://example.com"/>
      <outline type="rss" text="Systems Podcast Dup" xmlUrl="https://example.com/sys.xml"/>
      <outline type="rss" text="Audio Craft" xmlUrl="https://example.com/audio.xml"/>
    </outline>
  </body>
</opml>`

	feeds, err := Parse(strings.NewReader(raw))
	if err != nil {
		t.Fatalf("Parse OPML failed: %v", err)
	}
	if len(feeds) != 2 {
		t.Fatalf("got %d feeds, want 2: %+v", len(feeds), feeds)
	}
	if feeds[0].Title != "Systems Podcast" || feeds[0].FeedURL != "https://example.com/sys.xml" {
		t.Fatalf("unexpected feed[0]: %+v", feeds[0])
	}
}
