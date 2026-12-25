package management

import (
	"bytes"
	"encoding/json"
	"flag"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelusage"
)

var updateGolden = flag.Bool("update", false, "rewrite golden files")

// The wire contract of GET /v8/management/observability/usage/series, field names verbatim.
func TestModelUsageSeriesMatchesContract(t *testing.T) {
	gin.SetMode(gin.TestMode)
	loc, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 12, 18, 10, 0, 0, 0, loc)
	agg := modelusage.New(func() time.Time { return now }, 0)
	counters := func(n int64) modelusage.Counters {
		return modelusage.Counters{Requests: n, InputTokens: 1000 * n, OutputTokens: 200 * n, CachedTokens: 600 * n,
			CacheWriteTokens: 100 * n, ReasoningTokens: 50 * n, TotalTokens: 1200 * n, CostUSDMicros: 7500 * n}
	}
	partial := counters(6)
	partial.CostPartial = true
	agg.Add(modelusage.Key{Provider: "claude", Model: "claude-opus-5-6"}, partial)
	now = now.AddDate(0, 0, 7)
	const laptop, mini = "macbook-pro", "mac-mini"
	agg.Add(modelusage.Key{Provider: "claude", Model: "claude-opus-5-6", Node: laptop}, counters(4))
	agg.Add(modelusage.Key{Provider: "claude", Model: "claude-opus-5-6", Node: laptop, Subagent: true}, counters(3))
	agg.Add(modelusage.Key{Provider: "claude", Model: "claude-opus-5-6", Node: mini}, counters(2))
	failed := counters(1)
	failed.Failed = 1
	agg.Add(modelusage.Key{Provider: "claude", Model: "claude-sonnet-5-6", Node: mini, Subagent: true}, failed)
	unpriced := counters(5)
	unpriced.CostUSDMicros, unpriced.UnpricedRequests = 0, 5
	agg.Add(modelusage.Key{Provider: "claude", Model: "claude-sonnet-5-6", Node: laptop}, unpriced)

	rec := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(rec)
	c.Request = httptest.NewRequest(http.MethodGet, "/?from=2026-11-01&to=2026-12-25", nil)
	(&Handler{modelUsage: agg}).GetModelUsageSeries(c)
	if rec.Code != http.StatusOK {
		t.Fatalf("status=%d body=%s", rec.Code, rec.Body)
	}
	var got bytes.Buffer
	if err := json.Indent(&got, rec.Body.Bytes(), "", "  "); err != nil {
		t.Fatal(err)
	}
	got.WriteByte('\n')
	path := filepath.Join("testdata", "usage-series-day.golden.json")
	if *updateGolden {
		if err := os.MkdirAll("testdata", 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, got.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got.Bytes(), want) {
		t.Fatalf("answer differs from %s:\n%s", path, got.Bytes())
	}
}
