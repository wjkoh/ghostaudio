package itunes

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSearchPodcasts(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("media") != "podcast" || r.URL.Query().Get("term") != "systems" {
			t.Errorf("unexpected query: %s", r.URL.RawQuery)
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"resultCount":1,"results":[{"collectionId":12345,"collectionName":"Systems Show","artistName":"Alice Smith","feedUrl":"https://example.com/feed.xml","collectionViewUrl":"https://podcasts.apple.com/us/podcast/id12345"}]}`))
	}))
	defer srv.Close()

	c := &Client{BaseURL: srv.URL, HTTP: srv.Client()}
	shows, err := c.SearchPodcasts(context.Background(), "systems", 5)
	if err != nil {
		t.Fatalf("SearchPodcasts: %v", err)
	}
	if len(shows) != 1 || shows[0].FeedURL != "https://example.com/feed.xml" || shows[0].CollectionID != 12345 {
		t.Fatalf("unexpected shows: %+v", shows)
	}
}
