package api

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	proxyconfig "github.com/router-for-me/CLIProxyAPI/v8/internal/config"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/logging"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/modelusage"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/registry"
	"github.com/router-for-me/CLIProxyAPI/v8/internal/runtime/executor"
	"github.com/router-for-me/CLIProxyAPI/v8/sdk/cliproxy/auth"
)

func TestManagementV8UsageSeriesRoute(t *testing.T) {
	s := newManagementTestServer(t)
	get := func(key, query string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "/v8/management/observability/usage/series"+query, nil)
		req.RemoteAddr = "127.0.0.1:1234"
		req.Header.Set("Authorization", "Bearer "+key)
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		return rec
	}
	if rec := get("wrong", "?from=2026-12-01&to=2026-12-25"); rec.Code != http.StatusUnauthorized {
		t.Fatalf("wrong key: status=%d", rec.Code)
	}
	for query, want := range map[string]int{
		"?from=2026-12-01&to=2026-12-25":             http.StatusOK,
		"?from=2026-12-01&to=2026-12-25&bucket=hour": http.StatusOK,
		"?from=2025-11-21&to=2026-12-25":             http.StatusOK, // 400 days
		"?from=2025-11-20&to=2026-12-25":             http.StatusBadRequest,
		"?from=2026-12-25&to=2026-12-24":             http.StatusBadRequest,
		"?from=2026-02-30&to=2026-12-25":             http.StatusBadRequest,
		"?from=2026-12-1&to=2026-12-25":              http.StatusBadRequest,
		"?from=2026-12-25":                           http.StatusBadRequest,
		"":                                           http.StatusBadRequest,
		"?from=2026-12-01&to=2026-12-25&bucket=week": http.StatusBadRequest,
	} {
		rec := get("test-password", query)
		if rec.Code != want || (want == http.StatusBadRequest) != strings.Contains(rec.Body.String(), `"error"`) {
			t.Errorf("%q: status=%d want %d body=%s", query, rec.Code, want, rec.Body)
		}
	}
}

func TestMotherboardNodeIsCountedAndNeverSentUpstream(t *testing.T) {
	var upstream http.Header
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		upstream = r.Header.Clone()
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"id":"msg_1","type":"message","role":"assistant","model":"node-test","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":3,"output_tokens":2}}`))
	}))
	defer srv.Close()

	model := fmt.Sprintf("claude-node-header-test-%d", time.Now().UnixNano()) // the default aggregator is process-wide
	cfg := &proxyconfig.Config{}
	cfg.APIKeys = []string{"test-key"}
	s := newTestServerWithConfig(t, cfg)
	s.handlers.AuthManager.RegisterExecutor(executor.NewClaudeExecutor(cfg))
	credential := &auth.Auth{ID: "node-header-test", Provider: "claude", Status: auth.StatusActive, Attributes: map[string]string{
		"api_key": "upstream-key", "base_url": srv.URL,
		// A configured header can copy any client header upstream.
		"header:X-Copied-Node": "$X-Motherboard-Node",
	}}
	if _, err := s.handlers.AuthManager.Register(context.Background(), credential); err != nil {
		t.Fatal(err)
	}
	registry.GetGlobalRegistry().RegisterClient(credential.ID, credential.Provider, []*registry.ModelInfo{{ID: model}})
	t.Cleanup(func() { registry.GetGlobalRegistry().UnregisterClient(credential.ID) })

	send := func(node string) []string {
		t.Helper()
		upstream = nil
		req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"`+model+`","max_tokens":16,"messages":[{"role":"user","content":"hi"}]}`))
		req.Header.Set("Authorization", "Bearer test-key")
		req.Header.Set("Content-Type", "application/json")
		if node != "" {
			req.Header.Set("X-Motherboard-Node", node)
		}
		rec := httptest.NewRecorder()
		s.engine.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || upstream == nil {
			t.Fatalf("node %q: status=%d body=%s", node, rec.Code, rec.Body)
		}
		var names []string
		for name, values := range upstream {
			names = append(names, name)
			if node != "" && strings.Contains(strings.Join(values, " "), node) {
				t.Errorf("node %q reached the upstream in %s", node, name)
			}
		}
		slices.Sort(names)
		return names
	}
	plain := send("")
	for _, node := range []string{"mac-a", "mac-b", "mac-b", "Not_A_Node", "ends-with-dash-"} {
		if names := send(node); !slices.Equal(names, plain) {
			t.Errorf("node %q changes the upstream header set:\n got %v\nwant %v", node, names, plain)
		}
	}

	want := map[string]int64{"": 3, "mac-a": 1, "mac-b": 2} // both invalid names count as none
	got := map[string]int64{}
	for deadline := time.Now().Add(5 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
		clear(got)
		var sum int64
		q := modelusage.SeriesQuery{From: "2000-01-01", To: "9999-12-31", Bucket: modelusage.SeriesDay}
		for _, point := range modelusage.Default().Series(q).Points {
			for _, row := range point.Rows {
				if row.Model == model {
					got[row.Node] += row.Requests
					sum += row.Requests
				}
			}
		}
		if sum >= 6 { // usage is counted asynchronously
			break
		}
	}
	if len(got) != len(want) || got[""] != want[""] || got["mac-a"] != want["mac-a"] || got["mac-b"] != want["mac-b"] {
		t.Fatalf("requests per node %v, want %v", got, want)
	}
}

func TestMotherboardNodeStaysOutOfRequestLog(t *testing.T) {
	logsDir := t.TempDir()
	s := newTestServerWithOptions(t, WithRequestLoggerFactory(func(*proxyconfig.Config, string) logging.RequestLogger {
		return logging.NewFileRequestLogger(true, logsDir, "", 10)
	}))
	req := httptest.NewRequest(http.MethodPost, "/v1/messages", strings.NewReader(`{"model":"no-such-model"}`))
	req.Header.Set("Authorization", "Bearer test-key")
	req.Header.Set("X-Logged-Header", "logged-value")
	req.Header.Set("X-Motherboard-Node", "secret-node-name")
	s.engine.ServeHTTP(httptest.NewRecorder(), req)

	files, err := filepath.Glob(filepath.Join(logsDir, "*.log"))
	if err != nil || len(files) == 0 {
		t.Fatalf("no request log written: %v", err)
	}
	var logged strings.Builder
	for _, file := range files {
		raw, errRead := os.ReadFile(file)
		if errRead != nil {
			t.Fatal(errRead)
		}
		logged.Write(raw)
	}
	text := strings.ToLower(logged.String())
	if !strings.Contains(text, "x-logged-header: logged-value") {
		t.Fatalf("request headers not logged:\n%s", text)
	}
	if strings.Contains(text, "x-motherboard-node") || strings.Contains(text, "secret-node-name") {
		t.Fatalf("node header reached the request log:\n%s", text)
	}
}
