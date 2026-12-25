package modelusage

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func tokens(n int64) Counters { return Counters{Requests: 1, InputTokens: n, TotalTokens: n} }

func seriesOf(t *testing.T, agg *Aggregator, from, to, bucket string) UsageSeries {
	t.Helper()
	q, err := ParseSeriesQuery(from, to, bucket)
	if err != nil {
		t.Fatal(err)
	}
	return agg.Series(q)
}

// tokensByRow flattens a series to "start provider/model[/sub]@node" → total tokens.
func tokensByRow(s UsageSeries) map[string]int64 {
	got := map[string]int64{}
	for _, p := range s.Points {
		for _, r := range p.Rows {
			key := p.Start + " " + r.Provider + "/" + r.Model
			if r.Subagent {
				key += "/sub"
			}
			got[key+"@"+r.Node] += r.TotalTokens
		}
	}
	return got
}

func wantRows(t *testing.T, s UsageSeries, want map[string]int64) {
	t.Helper()
	if got := tokensByRow(s); !reflect.DeepEqual(got, want) {
		t.Fatalf("rows\n got %v\nwant %v", got, want)
	}
}

func reopen(t *testing.T, agg *Aggregator, path string, clock *fakeClock) *Aggregator {
	t.Helper()
	if err := agg.Flush(); err != nil {
		t.Fatal(err)
	}
	next := New(clock.Now, 0)
	next.Open(path)
	return next
}

func TestDayCountersSurviveRestartAndBucketRetention(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	clock := &fakeClock{now: at(t, mustZone(t, "Europe/Berlin"), "2026-12-25 10:00")}
	agg := New(clock.Now, 0)
	agg.Open(path)
	agg.Add(Key{Provider: "claude", Model: "opus"}, tokens(1))
	clock.Advance(24 * time.Hour)
	for _, node := range []string{"mac-a", "mac-b"} {
		agg.Add(Key{Provider: "claude", Model: "opus", Node: node}, tokens(2))
		agg.Add(Key{Provider: "claude", Model: "opus", Node: node, Subagent: true}, tokens(4))
	}
	clock.Advance(time.Hour)
	agg.Add(Key{Provider: "claude", Model: "opus", Node: "mac-a"}, tokens(8))

	want := map[string]int64{
		"2026-12-25 claude/opus@":          1,
		"2026-12-26 claude/opus@mac-a":     10,
		"2026-12-26 claude/opus@mac-b":     2,
		"2026-12-26 claude/opus/sub@mac-a": 4,
		"2026-12-26 claude/opus/sub@mac-b": 4,
	}
	agg = reopen(t, agg, path, clock)
	wantRows(t, seriesOf(t, agg, "2026-12-25", "2026-12-26", ""), want)

	clock.Advance(8 * 24 * time.Hour)
	agg.Add(Key{Provider: "claude", Model: "other-day"}, tokens(1)) // makes the next flush write
	agg = reopen(t, agg, path, clock)
	got := seriesOf(t, agg, "2026-12-25", "2026-12-26", "day")
	wantRows(t, got, want)
	if got.FirstDay != "2026-12-25" || got.NodeSince != "2026-12-26" || got.Timezone != "Europe/Berlin" {
		t.Fatalf("envelope %+v", got)
	}
	if hours := seriesOf(t, agg, "2026-12-25", "2026-12-26", "hour"); len(hours.Points) != 0 {
		t.Fatalf("hours past bucket retention: %+v", hours)
	}
}

func TestDaysPastRetentionAreDropped(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	clock := &fakeClock{now: at(t, time.UTC, "2026-01-01 12:00")}
	agg := New(clock.Now, 0)
	agg.Open(path)
	agg.Add(Key{Provider: "p", Model: "idle"}, tokens(1))
	clock.Advance(24 * time.Hour)
	agg.Add(Key{Provider: "p", Model: "idle"}, tokens(2))
	clock.Advance((RetentionDays - 1) * 24 * time.Hour) // 2026-01-02 is the 400th day back, today included
	for range 2 {
		got := seriesOf(t, agg, "2026-01-01", "2026-01-02", "")
		wantRows(t, got, map[string]int64{"2026-01-02 p/idle@": 2})
		if got.FirstDay != "2026-01-02" {
			t.Fatalf("first_day %s", got.FirstDay)
		}
		agg = reopen(t, agg, path, clock)
	}
	if total := findRow(t, agg.Snapshot(RangeTotal), "p", "idle", false); total.TotalTokens != 3 {
		t.Fatalf("total lost pruned days: %+v", total)
	}
}

func TestEvictionFoldsDaysIntoOther(t *testing.T) {
	clock := &fakeClock{now: at(t, time.UTC, "2026-12-01 12:00")}
	agg := New(clock.Now, 1)
	agg.Add(Key{Provider: "p", Model: "a", Node: "mac-a"}, tokens(1))
	clock.Advance(24 * time.Hour)
	agg.Add(Key{Provider: "p", Model: "b"}, tokens(2))
	clock.Advance(24 * time.Hour)
	agg.Add(Key{Provider: "p", Model: "c"}, tokens(4))
	got := seriesOf(t, agg, "2026-12-01", "2026-12-03", "")
	wantRows(t, got, map[string]int64{"2026-12-01 other/other@": 1, "2026-12-02 other/other@": 2, "2026-12-03 p/c@": 4})
	if got.NodeSince != "2026-12-01" {
		t.Fatalf("node_since %q lost with the evicted key", got.NodeSince)
	}
}

func TestHourSeriesClampsFromAndSeparatesRepeatedHour(t *testing.T) {
	loc := mustZone(t, "Europe/Berlin")
	clock := &fakeClock{now: time.Date(2026, 10, 25, 0, 30, 0, 0, time.UTC)} // 02:30 CEST, repeated as CET an hour later
	clock.now = clock.now.In(loc)
	agg := New(clock.Now, 0)
	key := Key{Provider: "p", Model: "m"}
	agg.Add(key, tokens(1))
	clock.Advance(20 * time.Minute)
	agg.Add(key, tokens(2))
	clock.Advance(40 * time.Minute)
	agg.Add(key, tokens(4))

	got := seriesOf(t, agg, "2026-01-01", "2026-10-25", "hour") // from is older than the buckets
	if got.From != "2026-10-18" || got.To != "2026-10-25" {
		t.Fatalf("clamped to %s..%s", got.From, got.To)
	}
	wantRows(t, got, map[string]int64{"2026-10-25T02:00:00+02:00 p/m@": 3, "2026-10-25T02:00:00+01:00 p/m@": 4})
	if got.Points[0].Start != "2026-10-25T02:00:00+02:00" {
		t.Fatalf("points out of order: %+v", got.Points)
	}
}

func TestParseSeriesQueryAcceptsFullRetention(t *testing.T) {
	if _, err := ParseSeriesQuery("2025-11-21", "2026-12-25", ""); err != nil {
		t.Fatalf("%d days inclusive refused: %v", RetentionDays, err)
	}
	if _, err := ParseSeriesQuery("2025-11-20", "2026-12-25", ""); err == nil {
		t.Fatalf("%d days accepted", RetentionDays+1)
	}
}

// state-4dd21a3d.state and ranges-4dd21a3d.golden.json were written by the code of commit 4dd21a3d.
func openOldState(t *testing.T, now string) (*Aggregator, *fakeClock, string) {
	t.Helper()
	raw, err := os.ReadFile(filepath.Join("testdata", "state-4dd21a3d.state"))
	if err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), FileName)
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{now: at(t, mustZone(t, "Europe/Berlin"), now)}
	agg := New(clock.Now, 0)
	agg.Open(path)
	return agg, clock, path
}

func TestOldStateSeedsDaysOnce(t *testing.T) {
	agg, clock, path := openOldState(t, "2026-12-24 15:05")
	want := map[string]int64{
		"2026-12-20 claude/claude-opus-5-6@":     101,
		"2026-12-20 claude/claude-opus-5-6/sub@": 41,
		"2026-12-21 claude/claude-opus-5-6@":     201,
		"2026-12-24 claude/claude-opus-5-6@":     301,
		"2026-12-24 codex/gpt-5@":                71,
	}
	got := seriesOf(t, agg, "2026-12-01", "2026-12-24", "")
	wantRows(t, got, want)
	if got.FirstDay != "2026-12-20" || got.NodeSince != "" {
		t.Fatalf("envelope %+v", got)
	}
	agg.Add(Key{Provider: "codex", Model: "gpt-5"}, tokens(1))
	want["2026-12-24 codex/gpt-5@"]++
	wantRows(t, seriesOf(t, reopen(t, agg, path, clock), "2026-12-01", "2026-12-24", ""), want)

	late, _, _ := openOldState(t, "2027-01-20 12:00") // every bucket is past its own retention
	want["2026-12-24 codex/gpt-5@"]--
	wantRows(t, seriesOf(t, late, "2026-12-01", "2026-12-24", ""), want)
}

func TestOldStateRangeAnswersUnchanged(t *testing.T) {
	agg, _, _ := openOldState(t, "2026-12-24 15:05")
	answers := map[Range]Snapshot{}
	for _, r := range allRanges {
		answers[r] = agg.Snapshot(r)
	}
	got, err := json.MarshalIndent(answers, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	want, err := os.ReadFile(filepath.Join("testdata", "ranges-4dd21a3d.golden.json"))
	if err != nil {
		t.Fatal(err)
	}
	if string(got)+"\n" != string(want) {
		t.Fatalf("range answers differ from 4dd21a3d's:\n%s", got)
	}
}

func TestRangeAnswersSumNodes(t *testing.T) {
	clock := &fakeClock{now: at(t, time.UTC, "2026-12-20 09:00")}
	split, plain := New(clock.Now, 0), New(clock.Now, 0)
	for i, node := range []string{"mac-a", "", "mac-b", "mac-a"} {
		for _, key := range []Key{{Provider: "claude", Model: "claude-opus-5-6"}, {Provider: "claude", Model: "claude-opus-5-6", Subagent: true}} {
			c := Counters{Requests: 1, TotalTokens: 1 << i, CostUSDMicros: 60_000_000, CostPartial: i == 0}
			plain.Add(key, c)
			key.Node = node
			split.Add(key, c)
		}
		clock.Advance(26 * time.Hour)
	}
	pool := soloPool(50, clock.Now().Add(24*time.Hour), clock.Now())
	for _, r := range allRanges {
		got, _ := json.Marshal(split.SnapshotWithQuota(r, pool))
		want, _ := json.Marshal(plain.SnapshotWithQuota(r, pool))
		if string(got) != string(want) {
			t.Fatalf("%s\n got %s\nwant %s", r, got, want)
		}
		if strings.Contains(string(got), "node") {
			t.Fatalf("%s names nodes: %s", r, got)
		}
	}
}

func TestNodeNameFloodOnOneModelKeepsOtherModelHistory(t *testing.T) {
	clock := &fakeClock{now: at(t, time.UTC, "2026-12-01 12:00")}
	agg := New(clock.Now, 0)
	agg.Add(Key{Provider: "p", Model: "history"}, tokens(7))
	clock.Advance(24 * time.Hour)
	agg.Add(Key{Provider: "p", Model: "history"}, tokens(5))
	clock.Advance(24 * time.Hour)
	for i := range 513 {
		agg.Add(Key{Provider: "p", Model: "flood", Node: fmt.Sprintf("node-%d", i)}, tokens(1))
	}

	if total := findRow(t, agg.Snapshot(RangeTotal), "p", "history", false); total.TotalTokens != 12 || total.Requests != 2 {
		t.Fatalf("history total %+v", total)
	}
	want := map[string]int64{"2026-12-01 p/history@": 7, "2026-12-02 p/history@": 5, "2026-12-03 p/flood@": 449}
	for i := range 64 {
		want[fmt.Sprintf("2026-12-03 p/flood@node-%d", i)] = 1
	}
	wantRows(t, seriesOf(t, agg, "2026-12-01", "2026-12-03", ""), want)
}

func TestAcceptedNodesOutliveEvictionAndRestart(t *testing.T) {
	path := filepath.Join(t.TempDir(), FileName)
	clock := &fakeClock{now: at(t, time.UTC, "2026-12-01 12:00")}
	agg := New(clock.Now, 1) // each node's key evicts the one before
	agg.Open(path)
	for i := range 64 {
		agg.Add(Key{Provider: "p", Model: "m", Node: fmt.Sprintf("node-%d", i)}, tokens(1))
	}
	agg = reopen(t, agg, path, clock)
	clock.Advance(24 * time.Hour)
	agg.Add(Key{Provider: "p", Model: "m", Node: "late"}, tokens(2))
	agg.Add(Key{Provider: "p", Model: "m", Node: "node-0"}, tokens(4))
	wantRows(t, seriesOf(t, agg, "2026-12-02", "2026-12-02", ""), map[string]int64{"2026-12-02 p/m@": 2, "2026-12-02 p/m@node-0": 4})
}
