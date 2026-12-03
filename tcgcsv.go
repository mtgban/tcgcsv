// Package tcgcsv is a client for tcgcsv.com, a public daily mirror and
// historical archive of TCGplayer's catalog and pricing. It exposes the
// category -> group -> products/prices hierarchy used to ingest the non-Magic
// games' prices into the long prices table.
//
// Etiquette (per tcgcsv.com/faq): a descriptive User-Agent is required,
// requests are throttled, and a full sync should run at most once per 24h. Use
// LastUpdated to gate a sync so we only pull when the upstream data is newer.
package tcgcsv

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

// DefaultBaseURL is the tcgcsv.com origin. Endpoints hang off /tcgplayer/,
// except last-updated.txt which sits at the root.
const DefaultBaseURL = "https://tcgcsv.com"

const defaultUserAgent = "mtgban-tcgcsv (+https://mtgban.com)"

// Per-request timeouts. These bound a single attempt (connect through reading
// the full body), applied via the request context; the daily price archive is
// far larger than the JSON endpoints and needs a much more generous ceiling so
// a slow-but-progressing download isn't cut off and retried into failure.
const (
	requestTimeout = 30 * time.Second
	archiveTimeout = 5 * time.Minute
)

// archiveThrottle is the least time between archive requests. tcgcsv answers
// 429 to anything faster.
const archiveThrottle = 5 * time.Second

// maxRetryWait is the longest Retry-After a retry waits out. A server asking
// for longer fails the request at once, rather than stalling the run on
// requests it has said it will refuse.
const maxRetryWait = 2 * time.Minute

// Known TCGplayer category ids, for reference and config. Magic (category 1) is
// intentionally absent: its prices are keyed by mtgjson uuid and come from
// another pipeline. Categories 21, 69, and 70 are junk per the tcgcsv FAQ and
// should not be ingested.
const (
	CategoryYuGiOh            = 2
	CategoryPokemon           = 3
	CategoryVanguard          = 16
	CategoryDragonBallSuper   = 27
	CategoryFleshAndBlood     = 62
	CategoryDigimon           = 63
	CategoryOnePiece          = 68
	CategoryLorcana           = 71
	CategoryStarWarsUnlimited = 79
	CategoryRiftbound         = 89
)

// GameConfig names a single game to ingest and the TCGplayer category it maps
// to. Adding a game is one more entry.
type GameConfig struct {
	Name       string `json:"name"`
	CategoryID int    `json:"category_id"`
}

// Config is the ingestion registry: a descriptive User-Agent and the list of
// games to pull. It is the reusable template — the ingestion jobs iterate Games.
type Config struct {
	UserAgent string       `json:"user_agent"`
	Games     []GameConfig `json:"games"`
}

// Client talks to tcgcsv.com with a shared throttle and bounded retries.
type Client struct {
	baseURL    string
	userAgent  string
	httpClient *http.Client
	throttle   time.Duration
	// archiveThrottle replaces throttle before an archive request.
	archiveThrottle time.Duration
	// retryWait and rateLimitWait are the backoff steps after a failure and
	// after a 429; the nth retry waits n steps, or longer if Retry-After asks.
	retryWait     time.Duration
	rateLimitWait time.Duration
	maxRetries    int
	// sleep waits d or until ctx is done; tests replace it to record waits.
	sleep func(ctx context.Context, d time.Duration) error

	mu      sync.Mutex
	lastReq time.Time
}

// ClientOption customizes a Client at construction.
type ClientOption func(*Client)

// WithBaseURL points the client at another origin than tcgcsv.com. Tests use it
// to stand a fake service up in front of the ingest jobs.
func WithBaseURL(u string) ClientOption {
	return func(c *Client) { c.baseURL = strings.TrimSuffix(u, "/") }
}

// WithThrottle sets the least time between requests; zero sends them at once.
func WithThrottle(d time.Duration) ClientOption {
	return func(c *Client) { c.throttle = d }
}

// WithArchiveThrottle sets the least time before a price archive request, in
// place of the WithThrottle interval; zero sends it at once.
func WithArchiveThrottle(d time.Duration) ClientOption {
	return func(c *Client) { c.archiveThrottle = d }
}

// NewClient builds a client from cfg. A blank User-Agent falls back to a
// descriptive default; tcgcsv.com blocks generic agents.
func NewClient(cfg Config, opts ...ClientOption) *Client {
	ua := strings.TrimSpace(cfg.UserAgent)
	if ua == "" {
		ua = defaultUserAgent
	}
	c := &Client{
		baseURL:   DefaultBaseURL,
		userAgent: ua,
		// No client-level Timeout: each request is bounded by its own context
		// deadline (requestTimeout / archiveTimeout) so the small JSON calls and
		// the large archive download don't share one ceiling.
		httpClient:      &http.Client{},
		throttle:        150 * time.Millisecond,
		archiveThrottle: archiveThrottle,
		retryWait:       500 * time.Millisecond,
		rateLimitWait:   5 * time.Second,
		maxRetries:      3,
		sleep:           sleepCtx,
	}
	for _, opt := range opts {
		opt(c)
	}
	return c
}

// envelope is the common response wrapper. The prices endpoint omits totalItems,
// so we don't rely on it.
type envelope[T any] struct {
	Success bool     `json:"success"`
	Errors  []string `json:"errors"`
	Results []T      `json:"results"`
}

// Category is a game/collection on TCGplayer (e.g. 71 = Disney Lorcana).
type Category struct {
	CategoryID  int    `json:"categoryId"`
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	ModifiedOn  string `json:"modifiedOn"`
}

// Group is a set within a category.
type Group struct {
	GroupID        int    `json:"groupId"`
	Name           string `json:"name"`
	Abbreviation   string `json:"abbreviation"`
	IsSupplemental bool   `json:"isSupplemental"`
	PublishedOn    string `json:"publishedOn"`
	ModifiedOn     string `json:"modifiedOn"`
	CategoryID     int    `json:"categoryId"`
}

// ExtendedData is a game-specific attribute on a product (Rarity, Number, ...).
type ExtendedData struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName"`
	Value       string `json:"value"`
}

// Product is a single catalog entry (a card or sealed item).
type Product struct {
	ProductID    int            `json:"productId"`
	Name         string         `json:"name"`
	CleanName    string         `json:"cleanName"`
	ImageURL     string         `json:"imageUrl"`
	CategoryID   int            `json:"categoryId"`
	GroupID      int            `json:"groupId"`
	URL          string         `json:"url"`
	ModifiedOn   string         `json:"modifiedOn"`
	ExtendedData []ExtendedData `json:"extendedData"`
}

// Extended returns the value of the named extendedData attribute (e.g.
// "Number", "Rarity"), or "" if absent.
func (p Product) Extended(name string) string {
	for _, e := range p.ExtendedData {
		if e.Name == name {
			return e.Value
		}
	}
	return ""
}

// Price is one product's price for a single printing sub-type. All price fields
// are pointers because tcgcsv reports genuine nulls (e.g. no market price yet),
// which must stay distinct from 0.
type Price struct {
	ProductID      int      `json:"productId"`
	LowPrice       *float64 `json:"lowPrice"`
	MidPrice       *float64 `json:"midPrice"`
	HighPrice      *float64 `json:"highPrice"`
	MarketPrice    *float64 `json:"marketPrice"`
	DirectLowPrice *float64 `json:"directLowPrice"`
	SubTypeName    string   `json:"subTypeName"`
}

// Categories returns every category tcgcsv mirrors.
func (c *Client) Categories(ctx context.Context) ([]Category, error) {
	return getResults[Category](ctx, c, "/tcgplayer/categories")
}

// Groups returns the sets within a category.
func (c *Client) Groups(ctx context.Context, categoryID int) ([]Group, error) {
	return getResults[Group](ctx, c, fmt.Sprintf("/tcgplayer/%d/groups", categoryID))
}

// Products returns the catalog for a group.
func (c *Client) Products(ctx context.Context, categoryID, groupID int) ([]Product, error) {
	return getResults[Product](ctx, c, fmt.Sprintf("/tcgplayer/%d/%d/products", categoryID, groupID))
}

// Prices returns the current prices for a group.
func (c *Client) Prices(ctx context.Context, categoryID, groupID int) ([]Price, error) {
	return getResults[Price](ctx, c, fmt.Sprintf("/tcgplayer/%d/%d/prices", categoryID, groupID))
}

// LastUpdated returns the timestamp of tcgcsv's most recent refresh. Callers
// gate a sync on this so we only pull when the upstream data is newer than what
// we already stored.
func (c *Client) LastUpdated(ctx context.Context) (time.Time, error) {
	body, status, err := c.do(ctx, c.baseURL+"/last-updated.txt", requestTimeout, c.throttle)
	if err != nil {
		return time.Time{}, err
	}
	if status != http.StatusOK {
		return time.Time{}, fmt.Errorf("tcgcsv: last-updated -> %d: %s", status, snippet(body))
	}
	s := strings.TrimSpace(string(body))
	// e.g. "2026-06-30T20:05:27+0000" — offset has no colon.
	t, err := time.Parse("2006-01-02T15:04:05-0700", s)
	if err != nil {
		return time.Time{}, fmt.Errorf("tcgcsv: parse last-updated %q: %w", s, err)
	}
	return t, nil
}

// getResults fetches a path and decodes the standard envelope. It is a free
// function because Go methods cannot take type parameters.
func getResults[T any](ctx context.Context, c *Client, path string) ([]T, error) {
	body, status, err := c.do(ctx, c.baseURL+path, requestTimeout, c.throttle)
	if err != nil {
		return nil, err
	}
	if status != http.StatusOK {
		return nil, fmt.Errorf("tcgcsv: %s -> %d: %s", path, status, snippet(body))
	}
	return decodeResults[T](body, path)
}

// decodeResults unmarshals an envelope and returns its results. Shared by the
// live endpoints and the historical archive reader.
func decodeResults[T any](data []byte, label string) ([]T, error) {
	var env envelope[T]
	if err := json.Unmarshal(data, &env); err != nil {
		return nil, fmt.Errorf("tcgcsv: decode %s: %w", label, err)
	}
	if !env.Success {
		return nil, fmt.Errorf("tcgcsv: %s: unsuccessful response: %v", label, env.Errors)
	}
	return env.Results, nil
}

// do issues a throttled GET, retrying transient failures (transport errors,
// 429, and 5xx) up to maxRetries times with a linear backoff: retryWait steps,
// or rateLimitWait steps after a 429, and never less than the response's
// Retry-After; one over maxRetryWait ends the retries. Each attempt starts at least gap after the
// previous request and is bounded by timeout via the request context. It
// returns the body and HTTP status for any final non-retryable response;
// callers decide how to treat a non-200 (e.g. the archive reader maps 404 to
// "no data that day").
func (c *Client) do(ctx context.Context, url string, timeout, gap time.Duration) (body []byte, status int, err error) {
	var lastErr error
	var backoff time.Duration
	for attempt := 0; attempt <= c.maxRetries; attempt++ {
		if attempt > 0 {
			if err := c.sleep(ctx, backoff); err != nil {
				return nil, 0, err
			}
		}
		c.wait(gap)

		steps := time.Duration(attempt + 1)
		b, statusCode, retryAfter, retryable, reqErr := c.doOnce(ctx, url, timeout)
		if reqErr != nil {
			lastErr = reqErr
			backoff = c.retryWait * steps
			continue
		}
		if retryable {
			if retryAfter > maxRetryWait {
				return nil, 0, fmt.Errorf("tcgcsv: %s -> %d, asking to retry after %s; giving up", url, statusCode, retryAfter)
			}
			lastErr = fmt.Errorf("tcgcsv: %s -> %d", url, statusCode)
			backoff = c.retryWait * steps
			if statusCode == http.StatusTooManyRequests {
				backoff = c.rateLimitWait * steps
			}
			backoff = max(backoff, retryAfter)
			continue
		}
		return b, statusCode, nil
	}
	return nil, 0, fmt.Errorf("tcgcsv: %s: giving up after %d attempts: %w", url, c.maxRetries+1, lastErr)
}

// sleepCtx waits d, or returns ctx's error if it ends first.
func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// parseRetryAfter reads a Retry-After header, in seconds or as an HTTP date;
// anything else, or a time already past, is zero.
func parseRetryAfter(h string, now time.Time) time.Duration {
	if secs, err := strconv.Atoi(h); err == nil {
		return max(time.Duration(secs)*time.Second, 0)
	}
	if t, err := http.ParseTime(h); err == nil {
		return max(t.Sub(now), 0)
	}
	return 0
}

// doOnce performs a single throttled GET bounded by timeout. retryable is true
// for a 429 or 5xx response, which the caller should back off and retry, no
// sooner than retryAfter.
func (c *Client) doOnce(ctx context.Context, url string, timeout time.Duration) (body []byte, status int, retryAfter time.Duration, retryable bool, err error) {
	if timeout > 0 {
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, timeout)
		defer cancel()
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, 0, 0, false, err
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, 0, false, err
	}
	b, err := io.ReadAll(resp.Body)
	resp.Body.Close()
	if err != nil {
		return nil, 0, 0, false, err
	}
	if resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500 {
		return nil, resp.StatusCode, parseRetryAfter(resp.Header.Get("Retry-After"), time.Now()), true, nil
	}
	return b, resp.StatusCode, 0, false, nil
}

// wait holds a request until gap has passed since the previous one,
// serializing callers so we stay a polite single-flight against tcgcsv.
func (c *Client) wait(gap time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if gap > 0 && !c.lastReq.IsZero() {
		if elapsed := time.Since(c.lastReq); elapsed < gap {
			time.Sleep(gap - elapsed)
		}
	}
	c.lastReq = time.Now()
}

func snippet(b []byte) string {
	const maxLen = 200
	s := strings.TrimSpace(string(b))
	if len(s) > maxLen {
		return s[:maxLen] + "..."
	}
	return s
}
