package opml

import (
	"encoding/xml"
	"fmt"
	"io"
	"os"
	"strings"
)

// Feed represents one podcast RSS feed imported from an OPML document.
type Feed struct {
	Title   string `json:"title"`
	FeedURL string `json:"feed_url"`
	HTMLURL string `json:"html_url,omitempty"`
}

type opmlDoc struct {
	Body struct {
		Outlines []outlineNode `xml:"outline"`
	} `xml:"body"`
}

type outlineNode struct {
	Text     string        `xml:"text,attr"`
	Title    string        `xml:"title,attr"`
	XMLURL   string        `xml:"xmlUrl,attr"`
	HTMLURL  string        `xml:"htmlUrl,attr"`
	Outlines []outlineNode `xml:"outline"`
}

// ParseFile reads and parses an OPML file exported from Apple Podcasts,
// Overcast, Pocket Casts, or Castro.
func ParseFile(path string) ([]Feed, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	return Parse(f)
}

// Parse extracts all RSS feeds recursively from an OPML stream.
func Parse(r io.Reader) ([]Feed, error) {
	var doc opmlDoc
	if err := xml.NewDecoder(r).Decode(&doc); err != nil {
		return nil, fmt.Errorf("decode OPML: %w", err)
	}
	seen := make(map[string]struct{})
	var out []Feed
	var walk func(nodes []outlineNode)
	walk = func(nodes []outlineNode) {
		for _, n := range nodes {
			u := strings.TrimSpace(n.XMLURL)
			if u != "" {
				if _, ok := seen[u]; !ok {
					seen[u] = struct{}{}
					title := strings.TrimSpace(n.Title)
					if title == "" {
						title = strings.TrimSpace(n.Text)
					}
					out = append(out, Feed{
						Title:   title,
						FeedURL: u,
						HTMLURL: strings.TrimSpace(n.HTMLURL),
					})
				}
			}
			if len(n.Outlines) > 0 {
				walk(n.Outlines)
			}
		}
	}
	walk(doc.Body.Outlines)
	return out, nil
}
