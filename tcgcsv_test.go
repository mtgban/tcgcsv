package tcgcsv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// testClient points a client at a test server with throttling and backoff
// disabled so unit tests stay fast.
func testClient(baseURL string) *Client {
	c := NewClient(Config{UserAgent: "test-agent/9.9"})
	c.baseURL = baseURL
	c.throttle = 0
	c.archiveThrottle = 0
	c.retryWait = 0
	c.rateLimitWait = 0
	return c
}

// recordWaits makes c's backoff return at once and returns the waits it was
// asked for, in order.
func recordWaits(c *Client) *[]time.Duration {
	var waits []time.Duration
	c.sleep = func(_ context.Context, d time.Duration) error {
		waits = append(waits, d)
		return nil
	}
	return &waits
}

func TestGroupsAndUserAgent(t *testing.T) {
	var gotUA string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		if r.URL.Path != "/tcgplayer/71/groups" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		fmt.Fprint(w, `{"totalItems":1,"success":true,"errors":[],"results":[
			{"groupId":17690,"name":"D23 Promos","abbreviation":"D23","isSupplemental":true,"categoryId":71}]}`)
	}))
	defer srv.Close()

	groups, err := testClient(srv.URL).Groups(context.Background(), 71)
	if err != nil {
		t.Fatalf("Groups: %v", err)
	}
	if len(groups) != 1 || groups[0].GroupID != 17690 || groups[0].Name != "D23 Promos" {
		t.Fatalf("unexpected groups: %+v", groups)
	}
	if gotUA != "test-agent/9.9" {
		t.Errorf("User-Agent = %q, want test-agent/9.9", gotUA)
	}
}

func TestPricesNullHandling(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":true,"errors":[],"results":[
			{"productId":454229,"lowPrice":1250.0,"midPrice":1250.0,"highPrice":1250.0,"marketPrice":null,"directLowPrice":null,"subTypeName":"Holofoil"},
			{"productId":454231,"lowPrice":1000.0,"midPrice":1000.0,"highPrice":1000.0,"marketPrice":925.99,"directLowPrice":null,"subTypeName":"Holofoil"}]}`)
	}))
	defer srv.Close()

	prices, err := testClient(srv.URL).Prices(context.Background(), 71, 17690)
	if err != nil {
		t.Fatalf("Prices: %v", err)
	}
	if len(prices) != 2 {
		t.Fatalf("got %d prices, want 2", len(prices))
	}
	// Null market/direct must decode to nil, not 0.
	if prices[0].MarketPrice != nil {
		t.Errorf("expected nil MarketPrice, got %v", *prices[0].MarketPrice)
	}
	if prices[0].DirectLowPrice != nil {
		t.Errorf("expected nil DirectLowPrice, got %v", *prices[0].DirectLowPrice)
	}
	if prices[0].LowPrice == nil || *prices[0].LowPrice != 1250.0 {
		t.Errorf("LowPrice = %v, want 1250.0", prices[0].LowPrice)
	}
	if prices[1].MarketPrice == nil || *prices[1].MarketPrice != 925.99 {
		t.Errorf("MarketPrice = %v, want 925.99", prices[1].MarketPrice)
	}
}

func TestProductExtended(t *testing.T) {
	p := Product{ExtendedData: []ExtendedData{
		{Name: "Rarity", Value: "Promo"},
		{Name: "Number", Value: "4"},
	}}
	if got := p.Extended("Number"); got != "4" {
		t.Errorf("Extended(Number) = %q, want 4", got)
	}
	if got := p.Extended("Missing"); got != "" {
		t.Errorf("Extended(Missing) = %q, want empty", got)
	}
}

func TestLastUpdatedParsing(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/last-updated.txt" {
			t.Errorf("unexpected path %q", r.URL.Path)
		}
		fmt.Fprint(w, "2026-06-30T20:05:27+0000\n")
	}))
	defer srv.Close()

	got, err := testClient(srv.URL).LastUpdated(context.Background())
	if err != nil {
		t.Fatalf("LastUpdated: %v", err)
	}
	want := time.Date(2026, 6, 30, 20, 5, 27, 0, time.UTC)
	if !got.Equal(want) {
		t.Errorf("LastUpdated = %v, want %v", got, want)
	}
}

func TestRetryThenSuccess(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) <= 2 {
			http.Error(w, "busy", http.StatusServiceUnavailable)
			return
		}
		fmt.Fprint(w, `{"success":true,"errors":[],"results":[]}`)
	}))
	defer srv.Close()

	if _, err := testClient(srv.URL).Categories(context.Background()); err != nil {
		t.Fatalf("Categories after retries: %v", err)
	}
	if n := calls.Load(); n != 3 {
		t.Errorf("server was hit %d times, want 3 (2 failures + 1 success)", n)
	}
}

func TestRetryExhausted(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		http.Error(w, "down", http.StatusBadGateway)
	}))
	defer srv.Close()

	if _, err := testClient(srv.URL).Groups(context.Background(), 71); err == nil {
		t.Fatal("expected error after exhausting retries")
	}
	if n := calls.Load(); n != 4 {
		t.Errorf("server was hit %d times, want 4 (maxRetries+1)", n)
	}
}

func TestUnsuccessfulEnvelope(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprint(w, `{"success":false,"errors":["bad category"],"results":[]}`)
	}))
	defer srv.Close()

	if _, err := testClient(srv.URL).Groups(context.Background(), 99999); err == nil {
		t.Fatal("expected error for unsuccessful envelope")
	}
}

// A 429 backs off in rateLimitWait steps, longer than the steps a 5xx gets,
// and never sooner than the Retry-After the server sent.
func TestRetryBackoff(t *testing.T) {
	for _, tc := range []struct {
		name       string
		status     int
		retryAfter string
		want       []time.Duration
	}{
		{"5xx", http.StatusBadGateway, "", []time.Duration{time.Second, 2 * time.Second}},
		{"429", http.StatusTooManyRequests, "", []time.Duration{5 * time.Second, 10 * time.Second}},
		{"429 asking for longer", http.StatusTooManyRequests, "30", []time.Duration{30 * time.Second, 30 * time.Second}},
		{"429 asking for less", http.StatusTooManyRequests, "1", []time.Duration{5 * time.Second, 10 * time.Second}},
		{"5xx asking for longer", http.StatusServiceUnavailable, "8", []time.Duration{8 * time.Second, 8 * time.Second}},
		{"429 asking for the cap", http.StatusTooManyRequests, "120", []time.Duration{maxRetryWait, maxRetryWait}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var calls atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if calls.Add(1) <= 2 {
					if tc.retryAfter != "" {
						w.Header().Set("Retry-After", tc.retryAfter)
					}
					w.WriteHeader(tc.status)
					return
				}
				fmt.Fprint(w, `{"success":true,"errors":[],"results":[]}`)
			}))
			defer srv.Close()

			c := testClient(srv.URL)
			c.retryWait = time.Second
			c.rateLimitWait = 5 * time.Second
			waits := recordWaits(c)
			if _, err := c.Categories(context.Background()); err != nil {
				t.Fatalf("Categories: %v", err)
			}
			if !slices.Equal(*waits, tc.want) {
				t.Errorf("waited %v, want %v", *waits, tc.want)
			}
		})
	}
}

// A Retry-After past maxRetryWait says the retries would be refused too, so the
// request fails on the first answer, naming the wait asked for.
func TestRetryAfterPastTheCapGivesUp(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Retry-After", "7200")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	c := testClient(srv.URL)
	waits := recordWaits(c)
	_, err := c.Categories(context.Background())
	if err == nil || !strings.Contains(err.Error(), "2h0m0s") {
		t.Errorf("Categories = %v, want an error naming the 2h wait", err)
	}
	if n := calls.Load(); n != 1 || len(*waits) != 0 {
		t.Errorf("%d request(s) and waits %v, want 1 and none", n, *waits)
	}
}

// A stop during a backoff ends the request instead of waiting it out.
func TestRetryBackoffStopsWithTheContext(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Retry-After", "60")
		w.WriteHeader(http.StatusTooManyRequests)
	}))
	defer srv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	c := testClient(srv.URL)
	c.sleep = func(ctx context.Context, d time.Duration) error {
		cancel()
		return sleepCtx(ctx, d)
	}
	if _, err := c.Categories(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Categories = %v, want context.Canceled", err)
	}
}

func TestParseRetryAfter(t *testing.T) {
	now := time.Date(2026, 12, 3, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		header string
		want   time.Duration
	}{
		{"", 0},
		{"7", 7 * time.Second},
		{"-3", 0},
		{"Thu, 03 Dec 2026 12:00:45 GMT", 45 * time.Second},
		{"Thu, 03 Dec 2026 11:00:00 GMT", 0},
		{"soon", 0},
	} {
		if got := parseRetryAfter(tc.header, now); got != tc.want {
			t.Errorf("parseRetryAfter(%q) = %v, want %v", tc.header, got, tc.want)
		}
	}
}
