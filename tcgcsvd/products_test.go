package tcgcsvd

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/mtgban/mtgban-website/timeseries"
	"github.com/mtgban/tcgcsv"
)

// fakeProducts is what fakeTCGCSV serves for group 17690. The first product is
// tcgcsv's own record, trimmed to the extendedData attributes around the two
// the catalog keeps; the second carries neither.
const fakeProducts = `{"totalItems":2,"success":true,"errors":[],"results":[
	{"productId":454229,"name":"Cruella De Vil - Miserable As Usual","cleanName":"Cruella De Vil Miserable As Usual",
	 "imageUrl":"https://tcgplayer-cdn.tcgplayer.com/product/454229_200w.jpg","categoryId":71,"groupId":17690,
	 "url":"https://www.tcgplayer.com/product/454229/lorcana-tcg-d23-promos-cruella-de-vil-miserable-as-usual",
	 "modifiedOn":"2025-09-23T11:16:19.493","imageCount":1,
	 "presaleInfo":{"isPresale":false,"releasedOn":null,"note":null},
	 "extendedData":[
		{"name":"Rarity","displayName":"Rarity","value":"Promo"},
		{"name":"Number","displayName":"Number","value":"4"},
		{"name":"Cost Ink","displayName":"Cost (Ink)","value":"2"},
		{"name":"PromoType","displayName":"Promo Type","value":"D23 Promo"}]},
	{"productId":454230,"name":"D23 Promo Pack","cleanName":"D23 Promo Pack","imageUrl":"","categoryId":71,
	 "groupId":17690,"url":"https://www.tcgplayer.com/product/454230","modifiedOn":"2025-09-23T11:16:19.493",
	 "extendedData":[]}]}`

// productStore keeps every catalog upsert.
type productStore struct {
	stubStore

	mu      sync.Mutex
	calls   int
	upserts []timeseries.TCGProduct
}

func (s *productStore) UpsertTCGProducts(_ context.Context, rows []timeseries.TCGProduct, _ int) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	s.upserts = append(s.upserts, rows...)
	return len(rows), nil
}

// Every catalog column comes from the product record: the collector number
// and rarity from extendedData, and empty where the product has neither.
func TestSyncProductsMapsTheCatalog(t *testing.T) {
	store := &productStore{}
	svc, _ := fakeService(t, &fakeTCGCSV{}, store)

	if err := svc.SyncProducts(context.Background()); err != nil {
		t.Fatalf("SyncProducts: %v", err)
	}

	want := []timeseries.TCGProduct{
		{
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
		},
		{
			ProductID:  454230,
			CategoryID: 71,
			GroupID:    17690,
			Name:       "D23 Promo Pack",
			CleanName:  "D23 Promo Pack",
			URL:        "https://www.tcgplayer.com/product/454230",
			ModifiedOn: "2025-09-23T11:16:19.493",
		},
	}
	if len(store.upserts) != len(want) {
		t.Fatalf("upserted %d products, want %d: %+v", len(store.upserts), len(want), store.upserts)
	}
	for i := range want {
		if store.upserts[i] != want[i] {
			t.Errorf("product %d:\n got %+v\nwant %+v", i, store.upserts[i], want[i])
		}
	}
}

// One game failing leaves the others synced, and the run still fails naming
// the game, so a partial sync is never reported as a clean one.
func TestSyncProductsIsolatesAFailingGame(t *testing.T) {
	store := &productStore{}
	svc, _ := fakeService(t, &fakeTCGCSV{}, store)
	// fakeTCGCSV answers 404 for every Pokemon path.
	svc.games = []tcgcsv.GameConfig{{Name: "Pokemon", CategoryID: 3}, {Name: "Disney Lorcana", CategoryID: 71}}

	err := svc.SyncProducts(context.Background())
	if err == nil {
		t.Fatal("SyncProducts succeeded with a game whose groups failed")
	}
	for _, want := range []string{"1 of 2", "category 3"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q lacks %q", err, want)
		}
	}
	if len(store.upserts) != 2 {
		t.Errorf("upserted %d products, want Lorcana's 2", len(store.upserts))
	}
}

// A game with no groups writes nothing rather than sending an empty upsert.
func TestSyncProductsSkipsAnEmptyGame(t *testing.T) {
	store := &productStore{}
	svc, _ := fakeService(t, &fakeTCGCSV{emptyGroups: true}, store)

	if err := svc.SyncProducts(context.Background()); err != nil {
		t.Fatalf("SyncProducts: %v", err)
	}
	if store.calls != 0 {
		t.Errorf("UpsertTCGProducts called %d times for a game with no products", store.calls)
	}
}
