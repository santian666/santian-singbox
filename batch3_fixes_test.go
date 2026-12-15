package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
)

func TestBatch3SwitchRunningModeContinuesOn404AndCatchesPostSwitchGlobalDirectConns(t *testing.T) {
	var mode atomic.Value
	mode.Store("rule")
	var fetchCalls atomic.Int32
	var closedMu sync.Mutex
	var closedIDs []string

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.URL.Path == "/configs" && r.Method == http.MethodPatch:
			mode.Store("global")
			w.WriteHeader(http.StatusNoContent)
		case r.URL.Path == "/configs" && r.Method == http.MethodGet:
			json.NewEncoder(w).Encode(map[string]any{"mode": mode.Load()})
		case r.URL.Path == "/connections" && r.Method == http.MethodGet:
			call := fetchCalls.Add(1)
			if call == 1 {
				json.NewEncoder(w).Encode(map[string]any{
					"connections": []map[string]any{
						{"id": "stale-404", "chains": []string{"direct"}},
						{"id": "err-500", "chains": []string{"direct"}},
						{"id": "must-close-1", "chains": []string{"direct"}},
						{"id": "keep-proxymap", "chains": []string{"proxy-map-out-1", "direct"}},
					},
				})
			} else {
				// Simulate a direct connection opened in the micro-window during SetMode("global")
				json.NewEncoder(w).Encode(map[string]any{
					"connections": []map[string]any{
						{"id": "must-close-1", "chains": []string{"direct"}},
						{"id": "window-direct-2", "chains": []string{"direct"}},
						{"id": "new-global-proxy", "chains": []string{"node-1", "proxy"}},
					},
				})
			}
		case strings.HasPrefix(r.URL.Path, "/connections/") && r.Method == http.MethodDelete:
			id := strings.TrimPrefix(r.URL.Path, "/connections/")
			closedMu.Lock()
			closedIDs = append(closedIDs, id)
			closedMu.Unlock()
			switch id {
			case "stale-404":
				w.WriteHeader(http.StatusNotFound)
			case "err-500":
				w.WriteHeader(http.StatusInternalServerError)
			default:
				w.WriteHeader(http.StatusNoContent)
			}
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	origAPI := clashAPIAddress
	clashAPIAddress = srv.Listener.Addr().String()
	defer func() { clashAPIAddress = origAPI }()

	app := &App{manager: &SingBoxManager{}}
	if err := app.switchRunningMode("global", "node-1"); err != nil {
		t.Fatalf("switchRunningMode failed: %v", err)
	}

	closedMu.Lock()
	got := append([]string(nil), closedIDs...)
	closedMu.Unlock()

	for _, want := range []string{"stale-404", "err-500", "must-close-1", "window-direct-2"} {
		if !slices.Contains(got, want) {
			t.Fatalf("expected connection %q to be attempted for close, got closed=%v", want, got)
		}
	}
	if slices.Contains(got, "keep-proxymap") || slices.Contains(got, "new-global-proxy") {
		t.Fatalf("unexpected non-direct or proxymap connection closed: %v", got)
	}
}

func TestBatch3QuickStopFlushesPendingSelectedDefault(t *testing.T) {
	dir := t.TempDir()
	cachePath := filepath.Join(dir, "cache.db")
	configPath := filepath.Join(dir, "sing-box.json")

	if err := os.WriteFile(cachePath, []byte("live-fakeip-bbolt"), 0600); err != nil {
		t.Fatal(err)
	}
	cfg := map[string]any{
		"outbounds": []any{
			map[string]any{"type": "selector", "tag": "proxy", "default": "node-old"},
		},
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}

	mgr := &SingBoxManager{cachePath: cachePath, config: configPath}
	mgr.writeCacheSelectedTag("node-old")

	// Queue delayed sync (250ms) and immediately stop before timer fires
	mgr.queueSelectedDefault("node-new")
	mgr.mu.Lock()
	_ = mgr.stopLocked(false, false, false)
	mgr.mu.Unlock()

	// Next startup with "node-new" MUST preserve cache.db because stopLocked flushed pendingSelectedTag!
	mgr.ensureCacheDBSelectedTag("node-new")
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("expected cache.db to be preserved after quick stop following node switch, got err=%v", err)
	}

	reRead, err := mgr.readRuntimeConfig()
	if err != nil {
		t.Fatalf("readRuntimeConfig: %v", err)
	}
	obs := reRead["outbounds"].([]any)
	if got := obs[0].(map[string]any)["default"]; got != "node-new" {
		t.Fatalf("expected sing-box.json selector default flushed to node-new on stop, got %v", got)
	}
}

func TestBatch3ConcurrentReadRuntimeConfigAndSaveSelectorNoRace(t *testing.T) {
	dir := t.TempDir()
	configPath := filepath.Join(dir, "sing-box.json")
	cachePath := filepath.Join(dir, "cache.db")
	cfg := map[string]any{
		"outbounds": []any{
			map[string]any{"type": "selector", "tag": "proxy", "default": "node-0"},
		},
	}
	raw, _ := json.MarshalIndent(cfg, "", "  ")
	if err := os.WriteFile(configPath, raw, 0600); err != nil {
		t.Fatal(err)
	}
	mgr := &SingBoxManager{config: configPath, cachePath: cachePath}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		idx := i
		wg.Add(2)
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				mgr.SyncSelectedDefault("node-" + string(rune('a'+(idx+j)%6)))
			}
		}()
		go func() {
			defer wg.Done()
			for j := 0; j < 10; j++ {
				c, err := mgr.readRuntimeConfig()
				if err != nil || c["outbounds"] == nil {
					t.Errorf("concurrent readRuntimeConfig failed: err=%v cfg=%v", err, c)
					return
				}
			}
		}()
	}
	wg.Wait()
}
