package main

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"
)

func writeFile(t *testing.T, dir, name, body string) string {
	t.Helper()
	path := filepath.Join(dir, name)
	err := os.WriteFile(path, []byte(body), 0o600)
	if err != nil {
		t.Fatal(err)
	}
	return path
}

func TestStaleGames(t *testing.T) {
	now := time.Date(2026, 11, 26, 21, 20, 0, 0, time.UTC)
	day := func(d int) time.Time { return time.Date(2026, 11, d, 0, 0, 0, 0, time.UTC) }
	rows := []gameRow{
		{Name: "Pokemon", CategoryID: 3, Latest: day(25), Stored: true},         // 45h20m
		{Name: "Disney Lorcana", CategoryID: 71, Latest: day(24), Stored: true}, // 69h20m
		{Name: "Gundam Card Game", CategoryID: 86},                              // nothing stored
	}
	got := staleGames(rows, now, 50*time.Hour)
	want := []string{"Disney Lorcana (71): 2026-11-24", "Gundam Card Game (86): none"}
	if !slices.Equal(got, want) {
		t.Errorf("staleGames = %q, want %q", got, want)
	}
	if got := staleGames(rows, now, 0); len(got) != 0 {
		t.Errorf("staleAfter 0 = %q, want none", got)
	}
}
