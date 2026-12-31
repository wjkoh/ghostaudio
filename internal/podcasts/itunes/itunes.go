package itunes

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

const DefaultBaseURL = "https://itunes.apple.com"

// Show represents one podcast search match returned by Apple's iTunes Search API.
type Show struct {
	CollectionID int64  `json:"collection_id"`
	Title        string `json:"title"`
	Artist       string `json:"artist"`
	FeedURL      string `json:"feed_url"`
	AppleURL     string `json:"apple_url"`
	ArtworkURL   string `json:"artwork_url,omitempty"`
}

// Client queries Apple's unauthenticated iTunes Search API for podcast discovery.
type Client struct {
	BaseURL string
	HTTP    *http.Client
}

// NewClient constructs a default iTunes Search client.
func NewClient() *Client {
	return &Client{
		BaseURL: DefaultBaseURL,
		HTTP:    &http.Client{Timeout: 10 * time.Second},
	}
}

type searchResponse struct {
	Results []struct {
		CollectionID      int64  `json:"collectionId"`
		CollectionName    string `json:"collectionName"`
		ArtistName        string `json:"artistName"`
		FeedURL           string `json:"feedUrl"`
		CollectionViewURL string `json:"collectionViewUrl"`
		ArtworkURL600     string `json:"artworkUrl600"`
	} `json:"results"`
}

// SearchPodcasts searches Apple Podcasts directory for shows matching term.
func (c *Client) SearchPodcasts(ctx context.Context, term string, limit int) ([]Show, error) {
	q := strings.TrimSpace(term)
	if q == "" {
		return nil, fmt.Errorf("search term is empty")
	}
	if limit <= 0 || limit > 50 {
		limit = 10
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	u, err := url.Parse(strings.TrimRight(base, "/") + "/search")
	if err != nil {
		return nil, err
	}
	params := u.Query()
	params.Set("media", "podcast")
	params.Set("term", q)
	params.Set("limit", strconv.Itoa(limit))
	u.RawQuery = params.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return nil, err
	}
	httpClient := c.HTTP
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("iTunes search HTTP %d", resp.StatusCode)
	}
	var parsed searchResponse
	if err := json.NewDecoder(resp.Body).Decode(&parsed); err != nil {
		return nil, err
	}
	out := make([]Show, 0, len(parsed.Results))
	for _, r := range parsed.Results {
		if r.FeedURL == "" {
			continue
		}
		out = append(out, Show{
			CollectionID: r.CollectionID,
			Title:        r.CollectionName,
			Artist:       r.ArtistName,
			FeedURL:      r.FeedURL,
			AppleURL:     r.CollectionViewURL,
			ArtworkURL:   r.ArtworkURL600,
		})
	}
	return out, nil
}
