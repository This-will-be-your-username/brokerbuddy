package main

import (
	"encoding/json"
	"path/filepath"
	"testing"
)

// Benchmarks for the whole-table passes that run after every edit. Run with:
//
//	go test -run xxx -bench . -benchmem
func benchDB(b *testing.B) *app {
	b.Helper()
	db, err := openDB(filepath.Join(b.TempDir(), "bench.db"))
	if err != nil {
		b.Fatal(err)
	}
	b.Cleanup(func() { db.Close() })
	if _, err := loadDemo(db, demoNow); err != nil {
		b.Fatal(err)
	}
	return &app{db: db}
}

func BenchmarkPlanRecategorize(b *testing.B) {
	a := benchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := planRecategorize(a.db, false); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRecategorize(b *testing.B) {
	a := benchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := recategorize(a.db); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkRecomputeIgnored(b *testing.B) {
	a := benchDB(b)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		if _, err := recomputeIgnored(a.db); err != nil {
			b.Fatal(err)
		}
	}
}

func BenchmarkApplyToSameMerchant(b *testing.B) {
	a := benchDB(b)
	var id string
	a.db.QueryRow(`SELECT plaid_txn_id FROM transactions WHERE manual=0 LIMIT 1`).Scan(&id)
	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		a.applyToSameMerchant(id, "Groceries")
	}
}

func TestChartsAPIKeepsItsShape(t *testing.T) {
	a := testApp(t)
	if _, err := loadDemo(a.db, demoNow); err != nil {
		t.Fatal(err)
	}
	c := newClient(t, a)
	var out struct {
		Txns       [][]any          `json:"txns"`
		Accounts   []map[string]any `json:"accounts"`
		Categories []map[string]any `json:"categories"`
		Groups     []string         `json:"groups"`
	}
	if err := json.NewDecoder(c.get("/api/transactions").Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	var n int
	a.db.QueryRow(`SELECT COUNT(*) FROM transactions WHERE ignored=0`).Scan(&n)
	if len(out.Txns) != n || n == 0 || len(out.Txns[0]) != 5 || len(out.Accounts) == 0 || len(out.Categories) == 0 || len(out.Groups) == 0 {
		t.Fatalf("txns %d (want %d), accounts %d, categories %d, groups %d", len(out.Txns), n, len(out.Accounts), len(out.Categories), len(out.Groups))
	}
}

func TestDatabaseUsesWAL(t *testing.T) {
	a := testApp(t)
	var mode string
	a.db.QueryRow(`PRAGMA journal_mode`).Scan(&mode)
	if mode != "wal" {
		t.Errorf("journal_mode = %q", mode)
	}
}

func TestRecategorizeLeavesSettledRowsAlone(t *testing.T) {
	a := testApp(t)
	if _, err := loadDemo(a.db, demoNow); err != nil {
		t.Fatal(err)
	}
	if _, err := recategorize(a.db); err != nil { // settle everything
		t.Fatal(err)
	}
	var before int
	a.db.QueryRow(`SELECT total_changes()`).Scan(&before)
	if n, err := recategorize(a.db); err != nil || n != 0 {
		t.Fatalf("changed %d, %v", n, err)
	}
	var after int
	a.db.QueryRow(`SELECT total_changes()`).Scan(&after)
	if after != before {
		t.Errorf("a second recategorize rewrote %d rows", after-before)
	}
}
