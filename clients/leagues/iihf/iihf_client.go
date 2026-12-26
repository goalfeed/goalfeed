package iihf

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"sync"
	"time"
)

// DefaultBaseURL is the public, login-free IIHF game-center API. It is
// undocumented; www.iihf.com sits behind a bot check and is deliberately not
// used.
const DefaultBaseURL = "https://game-center-api.iihf.com/game-center"

// UserAgent is sent on every request: a plain, honest product name.
const UserAgent = "GoalFeed (+https://goalfeed.ca)"

// MinRefresh is the shortest time between two network requests for the same
// URL. The API's CDN caches for 30 s (s-maxage=30), so asking more often only
// returns the same body.
const MinRefresh = 30 * time.Second

// MaxBackoff caps the wait after repeated failures for one URL.
const MaxBackoff = 10 * time.Minute

const defaultScheduleTTL = time.Minute
const maxBody = 2 << 20 // 2 MiB; the schedule is ~8 KiB

// ErrBackoff is returned while a URL is cooling down after a failure.
var ErrBackoff = errors.New("iihf: backing off after an error")

// ErrNotFound is returned for a 404: the document does not exist (yet). The
// game-center answers 404 for some per-game documents before the game starts.
// Callers must treat it as "no data", never as a reset to 0-0.
var ErrNotFound = errors.New("iihf: not found")

type cacheEntry struct {
	mu        sync.Mutex // held during the request so callers share one fetch
	body      []byte
	etag      string
	fetchedAt time.Time
	failures  int
	retryAt   time.Time
}

// IIHFApiClient fetches the game-center API politely: at most one request per
// URL per TTL (never under MinRefresh), conditional requests with
// If-None-Match, and an exponential backoff (30 s doubling to 10 min) after a
// failure. Build it with NewClient.
type IIHFApiClient struct {
	BaseURL string
	HTTP    *http.Client
	Now     func() time.Time

	mu          sync.Mutex
	cache       map[string]*cacheEntry
	scheduleTTL time.Duration
}

// NewClient returns a client for DefaultBaseURL.
func NewClient() *IIHFApiClient {
	return &IIHFApiClient{
		BaseURL: DefaultBaseURL,
		HTTP:    &http.Client{Timeout: 12 * time.Second},
		Now:     time.Now,
		cache:   map[string]*cacheEntry{},
	}
}

func (c *IIHFApiClient) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *IIHFApiClient) entry(url string) *cacheEntry {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.cache == nil {
		c.cache = map[string]*cacheEntry{}
	}
	e, ok := c.cache[url]
	if !ok {
		e = &cacheEntry{}
		c.cache[url] = e
	}
	return e
}

// fetch returns the body for path, from the cache when it is younger than
// ttl, otherwise from the network.
func (c *IIHFApiClient) fetch(path string, ttl time.Duration) ([]byte, error) {
	if ttl < MinRefresh {
		ttl = MinRefresh
	}
	base := c.BaseURL
	if base == "" {
		base = DefaultBaseURL
	}
	url := base + path
	e := c.entry(url)
	e.mu.Lock()
	defer e.mu.Unlock()

	now := c.now()
	if e.body != nil && now.Sub(e.fetchedAt) < ttl {
		return e.body, nil
	}
	if now.Before(e.retryAt) {
		return nil, ErrBackoff
	}

	body, notModified, etag, err := c.do(url, e.etag)
	if err != nil {
		e.failures++
		backoff := MaxBackoff
		if e.failures <= 5 {
			backoff = MinRefresh << (e.failures - 1)
		}
		if backoff > MaxBackoff {
			backoff = MaxBackoff
		}
		e.retryAt = now.Add(backoff)
		return nil, err
	}
	e.failures, e.retryAt = 0, time.Time{}
	e.fetchedAt = now
	if notModified {
		return e.body, nil
	}
	e.body, e.etag = body, etag
	return body, nil
}

func (c *IIHFApiClient) do(url, etag string) (body []byte, notModified bool, newEtag string, err error) {
	req, err := http.NewRequest(http.MethodGet, url, nil)
	if err != nil {
		return nil, false, "", err
	}
	req.Header.Set("User-Agent", UserAgent)
	req.Header.Set("Accept", "application/json")
	if etag != "" {
		req.Header.Set("If-None-Match", etag)
	}
	client := c.HTTP
	if client == nil {
		client = &http.Client{Timeout: 12 * time.Second}
	}
	resp, err := client.Do(req)
	if err != nil {
		return nil, false, "", fmt.Errorf("iihf: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	switch {
	case resp.StatusCode == http.StatusNotModified && etag != "":
		return nil, true, etag, nil
	case resp.StatusCode == http.StatusNotFound:
		return nil, false, "", ErrNotFound
	case resp.StatusCode != http.StatusOK:
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxBody))
		return nil, false, "", fmt.Errorf("iihf: %s answered %s", url, resp.Status)
	}
	b, err := io.ReadAll(io.LimitReader(resp.Body, maxBody))
	if err != nil {
		return nil, false, "", fmt.Errorf("iihf: reading %s: %w", url, err)
	}
	return b, false, resp.Header.Get("ETag"), nil
}

// SetScheduleTTL sets how long schedule answers are reused. The service sets
// it after each schedule read: 1 min around live games, up to 10 min when
// nothing is on or about to start.
func (c *IIHFApiClient) SetScheduleTTL(d time.Duration) {
	c.mu.Lock()
	c.scheduleTTL = d
	c.mu.Unlock()
}

func (c *IIHFApiClient) getScheduleTTL() time.Duration {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.scheduleTTL <= 0 {
		return defaultScheduleTTL
	}
	return c.scheduleTTL
}

// GetSchedule implements IIIHFApiClient.
func (c *IIHFApiClient) GetSchedule(tournamentID int) (Schedule, error) {
	body, err := c.fetch(fmt.Sprintf("/tournaments/%d/schedule", tournamentID), c.getScheduleTTL())
	if err != nil {
		return Schedule{}, err
	}
	return DecodeSchedule(body)
}

// GetGame implements IIIHFApiClient. Reused for MinRefresh (30 s).
func (c *IIHFApiClient) GetGame(tournamentID, gameNumber int) (Game, error) {
	body, err := c.fetch(fmt.Sprintf("/tournaments/%d/games/%d", tournamentID, gameNumber), MinRefresh)
	if err != nil {
		return Game{}, err
	}
	return DecodeGame(body)
}

// GetTournament implements IIIHFApiClient. Teams and dates change rarely, so
// the answer is reused for 6 hours.
func (c *IIHFApiClient) GetTournament(tournamentID int) (Tournament, error) {
	body, err := c.fetch(fmt.Sprintf("/tournaments/%d", tournamentID), 6*time.Hour)
	if err != nil {
		return Tournament{}, err
	}
	return DecodeTournament(body)
}
