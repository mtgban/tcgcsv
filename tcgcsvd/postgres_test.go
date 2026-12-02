package tcgcsvd

import (
	"cmp"
	"context"
	"database/sql"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mtgban/mtgban-website/timeseries"
	"github.com/mtgban/tcgcsv"
)

// The tests in this file run the jobs against a real Postgres through
// *timeseries.Client, where the fakes elsewhere stand in for it: the freshness
// cursor, the upsert keys, the catalog columns and the advisory lock all live
// in timeseries and only show up against a database. They run only with
// TCGCSVD_TEST_POSTGRES=1 and the libpq PG* variables naming a server; each
// test creates its own database there and drops it afterwards, so the role
// needs CREATEDB and nothing already on the server is touched.
//
//	TCGCSVD_TEST_POSTGRES=1 PGHOST=localhost PGUSER=postgres go test ./tcgcsvd/ -run Postgres

// pgSchemaFiles are the website's fresh-database steps from
// db_migration/README.md, minus the off-peak FK validation.
var pgSchemaFiles = []string{"01_schema.sql", "02_seed_providers.sql", "05_indexes.sql"}

// pgDatabase creates a database with the price schema the pinned timeseries
// expects and returns a client on it.
func pgDatabase(t *testing.T) (*timeseries.Client, timeseries.SQLConfig) {
	t.Helper()
	if os.Getenv("TCGCSVD_TEST_POSTGRES") != "1" {
		t.Skip("TCGCSVD_TEST_POSTGRES not set")
	}
	port, _ := strconv.Atoi(os.Getenv("PGPORT"))
	if port == 0 {
		port = 5432
	}
	cfg := timeseries.SQLConfig{
		Host:     os.Getenv("PGHOST"),
		Port:     port,
		User:     os.Getenv("PGUSER"),
		Password: os.Getenv("PGPASSWORD"),
		DBName:   cmp.Or(os.Getenv("PGDATABASE"), "postgres"),
		SSLMode:  cmp.Or(os.Getenv("PGSSLMODE"), "disable"),
	}

	admin, err := sql.Open("postgres", cfg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := admin.Close(); err != nil {
			t.Error(err)
		}
	})
	name := fmt.Sprintf("tcgcsvd_test_%d", time.Now().UnixNano())
	if _, err := admin.Exec("CREATE DATABASE " + name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if _, err := admin.Exec("DROP DATABASE " + name + " WITH (FORCE)"); err != nil {
			t.Errorf("dropping %s: %v", name, err)
		}
	})
	cfg.DBName = name

	applySchema(t, cfg)
	db, err := timeseries.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := db.Close(); err != nil {
			t.Error(err)
		}
	})
	return db, cfg
}

// applySchema runs pgSchemaFiles from the mtgban-website version go.mod pins,
// so the schema moves with each timeseries bump. The files are written for
// psql; its backslash commands only time and echo, and are dropped.
func applySchema(t *testing.T, cfg timeseries.SQLConfig) {
	t.Helper()
	out, err := exec.Command("go", "list", "-m", "-f", "{{.Dir}}", "github.com/mtgban/mtgban-website").Output()
	if err != nil {
		t.Fatalf("locating mtgban-website: %v", err)
	}
	dir := filepath.Join(strings.TrimSpace(string(out)), "db_migration")

	db, err := sql.Open("postgres", cfg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, name := range pgSchemaFiles {
		body, err := os.ReadFile(filepath.Join(dir, name))
		if err != nil {
			t.Fatal(err)
		}
		var lines []string
		for _, line := range strings.Split(string(body), "\n") {
			if !strings.HasPrefix(strings.TrimSpace(line), `\`) {
				lines = append(lines, line)
			}
		}
		if _, err := db.Exec(strings.Join(lines, "\n")); err != nil {
			t.Fatalf("%s: %v", name, err)
		}
	}
}

// pgCount runs a count query on the test database.
func pgCount(t *testing.T, cfg timeseries.SQLConfig, query string, args ...any) int {
	t.Helper()
	db, err := sql.Open("postgres", cfg.DSN())
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(query, args...).Scan(&n); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return n
}

// The daily job stores the snapshot under its date, the cursor then holds that
// date, and the next run sees it and leaves tcgcsv alone.
func TestPostgresDailyIngest(t *testing.T) {
	db, cfg := pgDatabase(t)
	today := time.Now().UTC().Truncate(24 * time.Hour)
	fake := &fakeTCGCSV{lastUpdated: today.Add(20 * time.Hour)}
	svc, _ := fakeService(t, fake, db)
	ctx := context.Background()

	if err := svc.IngestLatest(ctx); err != nil {
		t.Fatalf("IngestLatest: %v", err)
	}
	if n := pgCount(t, cfg, "SELECT count(*) FROM prices WHERE date = $1", today); n != pricesPerFakeProduct {
		t.Errorf("prices holds %d rows for %s, want %d", n, today.Format("2006-01-02"), pricesPerFakeProduct)
	}
	latest, ok, err := db.LatestIngestDate(ctx, 71)
	if err != nil {
		t.Fatal(err)
	}
	if !ok || !latest.Equal(today) {
		t.Fatalf("LatestIngestDate = %s, %v; want %s", latest, ok, today.Format("2006-01-02"))
	}

	calls := fake.priceRequests()
	if err := svc.IngestLatest(ctx); err != nil {
		t.Fatalf("second IngestLatest: %v", err)
	}
	if n := fake.priceRequests() - calls; n != 0 {
		t.Errorf("the second run fetched prices %d time(s) for a date already stored", n)
	}
}

// A backfilled day lands under its own date, and backfilling it again
// overwrites it rather than adding rows: closing a gap with -force is safe.
func TestPostgresBackfillIsIdempotent(t *testing.T) {
	need7z(t)
	db, cfg := pgDatabase(t)
	svc, _ := fakeService(t, &fakeTCGCSV{archiveFile: archiveFixture}, db)
	day := time.Date(2026, 11, 30, 0, 0, 0, 0, time.UTC)

	for run := 1; run <= 2; run++ {
		err := svc.Backfill(context.Background(), BackfillOptions{From: "2026-11-30", To: "2026-11-30", Force: true})
		if err != nil {
			t.Fatalf("run %d: %v", run, err)
		}
		if n := pgCount(t, cfg, "SELECT count(*) FROM prices WHERE date = $1", day); n != 80 {
			t.Errorf("after run %d prices holds %d rows for 2026-11-30, want 80", run, n)
		}
	}
	if n := pgCount(t, cfg, "SELECT count(*) FROM variants WHERE tcgp_category_id = 71"); n != 20 {
		t.Errorf("variants holds %d Lorcana rows, want the archive's 20", n)
	}
}

// The catalog row the website reads back is the one the sync wrote.
func TestPostgresSyncProducts(t *testing.T) {
	db, _ := pgDatabase(t)
	svc, _ := fakeService(t, &fakeTCGCSV{}, db)

	if err := svc.SyncProducts(context.Background()); err != nil {
		t.Fatalf("SyncProducts: %v", err)
	}
	got, ok, err := db.GetTCGProduct(context.Background(), 454229)
	if err != nil || !ok {
		t.Fatalf("GetTCGProduct = %v, %v", ok, err)
	}
	want := timeseries.TCGProduct{
		ProductID:  454229,
		CategoryID: 71,
		GroupID:    17690,
		Name:       "Cruella De Vil - Miserable As Usual",
		CleanName:  "Cruella De Vil Miserable As Usual",
		Number:     "4",
		Rarity:     "Promo",
		ImageURL:   "https://tcgplayer-cdn.tcgplayer.com/product/454229_200w.jpg",
		URL:        "https://www.tcgplayer.com/product/454229/lorcana-tcg-d23-promos-cruella-de-vil-miserable-as-usual",
		ModifiedOn: "2025-09-23T11:16:19.493",
	}
	if got != want {
		t.Errorf("read back\n %+v\nwant\n %+v", got, want)
	}
}

// While one process holds the crawl lock, another on its own connection skips
// its run, and gets it once the first is done.
func TestPostgresCrawlLockIsExclusive(t *testing.T) {
	db, cfg := pgDatabase(t)
	other, err := timeseries.NewClient(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := other.Close(); err != nil {
			t.Error(err)
		}
	})
	games := tcgcsv.Config{Games: []tcgcsv.GameConfig{{Name: "Disney Lorcana", CategoryID: 71}}}
	first, err := New(games, db)
	if err != nil {
		t.Fatal(err)
	}
	second, err := New(games, other)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	secondRan := false
	err = first.WithCrawlLock(ctx, "first", func() error {
		return second.WithCrawlLock(ctx, "second", func() error { secondRan = true; return nil })
	})
	if err != nil {
		t.Fatal(err)
	}
	if secondRan {
		t.Error("the second process crawled while the first held the lock")
	}
	if err := second.WithCrawlLock(ctx, "second", func() error { secondRan = true; return nil }); err != nil {
		t.Fatal(err)
	}
	if !secondRan {
		t.Error("the lock was not released when the first run finished")
	}
}
