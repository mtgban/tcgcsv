package tcgcsv

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// The notice tcgcsv serves for every date under /archive/ while the archive is
// withdrawn, trimmed.
const withdrawalNotice = "The price archive has been temporarily removed due to rising server costs and its growing moderation burden."

// A 403 is tcgcsv refusing the whole archive, not a gap on one date, and the
// reason is in the body. Callers branch on the sentinel to stop asking for more
// dates, and an operator needs the notice itself to know what happened.
func TestFetchPriceArchiveWithdrawn(t *testing.T) {
	var calls int
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.WriteHeader(http.StatusForbidden)
		fmt.Fprint(w, withdrawalNotice)
	}))
	defer srv.Close()

	_, found, err := testClient(srv.URL).FetchPriceArchive(context.Background(), ArchiveEpoch, nil)
	if !errors.Is(err, ErrArchiveUnavailable) {
		t.Fatalf("err = %v, want ErrArchiveUnavailable", err)
	}
	if found {
		t.Error("found = true for a withdrawn archive")
	}
	if !strings.Contains(err.Error(), "rising server costs") {
		t.Errorf("error should carry the upstream notice, got %q", err)
	}
	// A 403 is not transient: retrying it three more times is three more refusals.
	if calls != 1 {
		t.Errorf("server was hit %d times, want 1", calls)
	}
}

// A date tcgcsv simply has no archive for is a day to skip, not a failure.
func TestFetchPriceArchiveMissingDay(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.NotFound(w, r)
	}))
	defer srv.Close()

	byCat, found, err := testClient(srv.URL).FetchPriceArchive(context.Background(),
		time.Date(2026, 9, 20, 0, 0, 0, 0, time.UTC), nil)
	if err != nil {
		t.Fatalf("FetchPriceArchive: %v", err)
	}
	if found || byCat != nil {
		t.Errorf("found=%v byCategory=%v, want false/nil", found, byCat)
	}
}

// tcgcsv answers 429 to archive requests closer together than archiveThrottle,
// so consecutive days must be spaced by it even with the client throttle off.
func TestFetchPriceArchivePaced(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(http.NotFound))
	defer srv.Close()

	const gap = 50 * time.Millisecond
	c := testClient(srv.URL)
	c.archiveThrottle = gap
	begin := time.Now()
	for day := range 3 {
		if _, _, err := c.FetchPriceArchive(context.Background(), ArchiveEpoch.AddDate(0, 0, day), nil); err != nil {
			t.Fatalf("FetchPriceArchive: %v", err)
		}
	}
	if elapsed := time.Since(begin); elapsed < 2*gap {
		t.Errorf("3 archive requests took %v, want at least %v between each", elapsed, gap)
	}
}

// A 429 is how a client learns it went too fast, so its retry must wait the
// archive gap too. retryWait is 0 in testClient, leaving only archiveThrottle
// to space the two requests.
func TestFetchPriceArchiveRetryPaced(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			http.Error(w, "Limit requests to 1 request every 5 seconds.", http.StatusTooManyRequests)
			return
		}
		http.NotFound(w, r)
	}))
	defer srv.Close()

	const gap = 50 * time.Millisecond
	c := testClient(srv.URL)
	c.archiveThrottle = gap
	begin := time.Now()
	if _, _, err := c.FetchPriceArchive(context.Background(), ArchiveEpoch, nil); err != nil {
		t.Fatalf("FetchPriceArchive: %v", err)
	}
	if n := calls.Load(); n != 2 {
		t.Fatalf("server was hit %d times, want 2 (a 429, then its retry)", n)
	}
	// Timed at the client: the retry cannot be sent before begin+gap, whereas
	// arrival times at the server also carry the first request's latency.
	if elapsed := time.Since(begin); elapsed < gap {
		t.Errorf("the retry came %v after the 429'd request, want at least %v", elapsed, gap)
	}
}

// archiveFixture serves testdata/prices-2026-11-30.ppmd.7z, three entries of
// tcgcsv's archive for that day repacked as solid PPMd like the original:
// Pokemon group 1401 (12 prices), Lorcana group 17690 (20) and an empty group
// of category 94.
func archiveFixture(t *testing.T) *Client {
	t.Helper()
	// The deploy workflow's backfill relies on ubuntu-latest shipping 7z, so
	// CI fails without one where a laptop skips.
	if _, err := find7z(); err != nil {
		if os.Getenv("CI") != "" {
			t.Fatal(err)
		}
		t.Skip(err)
	}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/archive/tcgplayer/prices-2026-11-30.ppmd.7z" {
			http.NotFound(w, r)
			return
		}
		http.ServeFile(w, r, "testdata/prices-2026-11-30.ppmd.7z")
	}))
	t.Cleanup(srv.Close)
	return testClient(srv.URL)
}

var archiveDay = time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

// A real archive extracts and decodes, keeping only the categories asked for.
func TestFetchPriceArchiveExtracts(t *testing.T) {
	c := archiveFixture(t)

	byCat, found, err := c.FetchPriceArchive(context.Background(), archiveDay, map[int]bool{71: true})
	if err != nil {
		t.Fatalf("FetchPriceArchive: %v", err)
	}
	if !found {
		t.Fatal("found = false for an archive that was served")
	}
	if len(byCat) != 1 || len(byCat[71]) != 20 {
		t.Fatalf("got %d categories, %d Lorcana prices; want only Lorcana's 20", len(byCat), len(byCat[71]))
	}
	p := byCat[71][0]
	if p.ProductID != 454233 || p.SubTypeName != "Normal" || p.LowPrice == nil || *p.LowPrice != 2200 || p.DirectLowPrice != nil {
		t.Errorf("first Lorcana price = %+v, want product 454233 Normal, low 2200, no direct low", p)
	}

	all, _, err := c.FetchPriceArchive(context.Background(), archiveDay, nil)
	if err != nil {
		t.Fatalf("FetchPriceArchive, every category: %v", err)
	}
	if len(all[3]) != 12 || len(all[71]) != 20 {
		t.Errorf("every category: %d Pokemon, %d Lorcana prices; want 12 and 20", len(all[3]), len(all[71]))
	}
}

// A category the day's archive does not hold (a game that did not exist yet)
// is an empty day, not an error.
func TestFetchPriceArchiveAbsentCategory(t *testing.T) {
	byCat, found, err := archiveFixture(t).FetchPriceArchive(context.Background(), archiveDay, map[int]bool{CategoryVanguard: true})
	if err != nil {
		t.Fatalf("FetchPriceArchive: %v", err)
	}
	if !found || len(byCat) != 0 {
		t.Errorf("found=%v, %d categories; want found and none", found, len(byCat))
	}
}

func TestCategoryFromArchivePath(t *testing.T) {
	for _, tc := range []struct {
		path string
		cat  int
		ok   bool
	}{
		{"2024-02-08/71/17690/prices", 71, true},
		{"2024-02-08/71/17690/products", 0, false},
		{"2024-02-08/71/prices", 0, false},
		{"2024-02-08/lorcana/17690/prices", 0, false},
	} {
		cat, ok := categoryFromArchivePath(tc.path)
		if cat != tc.cat || ok != tc.ok {
			t.Errorf("categoryFromArchivePath(%q) = %d, %v; want %d, %v", tc.path, cat, ok, tc.cat, tc.ok)
		}
	}
}
