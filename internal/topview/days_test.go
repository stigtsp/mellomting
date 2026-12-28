package topview

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"mellomting/internal/adminapi"
	"mellomting/internal/usagehist"
)

// A day without a midnight, where daylight saving starts then, still goes
// by its own name.
func TestDayRowsNameDayWithoutMidnight(t *testing.T) {
	loc, err := time.LoadLocation("America/Santiago")
	if err != nil {
		t.Skip(err)
	}
	now := time.Date(2026, 9, 8, 12, 0, 0, 0, loc)
	p := filepath.Join(t.TempDir(), "usage.jsonl")
	if err := os.WriteFile(p, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	h, err := usagehist.OpenIn(p, now, loc)
	if err != nil {
		t.Fatal(err)
	}
	m := NewModel(loc)
	m.Apply(adminapi.Stats{NowMillis: now.UnixMilli()})
	m.usage = h
	rows := dayRows(m)
	for i, want := range []string{"today", "Mon Sep 7", "Sun Sep 6", "Sat Sep 5"} {
		if rows[i].name != want {
			t.Errorf("row %d is %q, want %q", i, rows[i].name, want)
		}
	}
}
