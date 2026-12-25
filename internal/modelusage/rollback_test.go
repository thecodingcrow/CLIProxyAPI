package modelusage

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"
)

// The state file as commit 4dd21a3d declares it. Frozen: the pin can move back to that binary, so these
// types follow that commit, never the current ones.
type counters4dd21a3d struct {
	Requests         int64 `json:"requests"`
	Failed           int64 `json:"failed"`
	InputTokens      int64 `json:"input_tokens"`
	OutputTokens     int64 `json:"output_tokens"`
	CachedTokens     int64 `json:"cached_tokens"`
	ReasoningTokens  int64 `json:"reasoning_tokens"`
	TotalTokens      int64 `json:"total_tokens"`
	CacheWriteTokens int64 `json:"cache_write_tokens"`
	CostUSDMicros    int64 `json:"cost_usd_micros"`
	UnpricedRequests int64 `json:"unpriced_requests"`
	CostPartial      bool  `json:"cost_partial,omitempty"`
}

type state4dd21a3d struct {
	Version int       `json:"version"`
	Priced  bool      `json:"priced,omitempty"`
	Since   time.Time `json:"since"`
	Series  []struct {
		Provider string           `json:"provider"`
		Model    string           `json:"model"`
		Subagent bool             `json:"subagent"`
		LastID   int64            `json:"last_id"`
		Total    counters4dd21a3d `json:"total"`
		Buckets  []struct {
			ID int64 `json:"id"`
			counters4dd21a3d
		} `json:"buckets"`
	} `json:"series"`
}

func (c *counters4dd21a3d) add(o counters4dd21a3d) {
	sum, other := reflect.ValueOf(c).Elem(), reflect.ValueOf(o)
	for i := range sum.NumField() {
		if f := sum.Field(i); f.Kind() == reflect.Bool {
			f.SetBool(f.Bool() || other.Field(i).Bool())
		} else {
			f.SetInt(f.Int() + other.Field(i).Int())
		}
	}
}

// That loader refuses any version but 1 and adds up series with an equal provider, model and subagent flag.
func TestLoaderOf4dd21a3dReadsNewFile(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	clock := &fakeClock{now: at(t, time.UTC, "2026-12-25 10:00")}
	agg := New(clock.Now, 0)
	agg.Open(path)
	full := Counters{Requests: 1, Failed: 1, InputTokens: 10, OutputTokens: 5, CachedTokens: 4, ReasoningTokens: 3,
		TotalTokens: 15, CacheWriteTokens: 2, CostUSDMicros: 7, UnpricedRequests: 1, CostPartial: true}
	key := Key{Provider: "claude", Model: "opus", Node: "mac-a"}
	agg.Add(key, full)
	clock.Advance(8 * 24 * time.Hour) // the first request stays only in the total
	agg.Add(key, full)
	key.Node = "mac-b"
	agg.Add(key, full)
	if err := agg.Flush(); err != nil {
		t.Fatal(err)
	}

	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var state state4dd21a3d
	if err := json.Unmarshal(raw, &state); err != nil {
		t.Fatal(err)
	}
	if state.Version != 1 || !state.Priced || !state.Since.Equal(at(t, time.UTC, "2026-12-25 10:00")) {
		t.Fatalf("header %+v", state)
	}
	var total, buckets counters4dd21a3d
	for _, s := range state.Series {
		if s.Provider != "claude" || s.Model != "opus" || s.Subagent {
			t.Fatalf("series %+v", s)
		}
		total.add(s.Total)
		for _, b := range s.Buckets {
			buckets.add(b.counters4dd21a3d)
		}
	}
	if want := (counters4dd21a3d{3, 3, 30, 15, 12, 9, 45, 6, 21, 3, true}); total != want {
		t.Fatalf("total %+v, want %+v", total, want)
	}
	if want := (counters4dd21a3d{2, 2, 20, 10, 8, 6, 30, 4, 14, 2, true}); buckets != want {
		t.Fatalf("buckets %+v, want %+v", buckets, want)
	}
}
