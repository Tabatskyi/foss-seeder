package web

import (
	"bufio"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"foss-seeder/internal/config"
	"foss-seeder/internal/feed"
	"foss-seeder/internal/logger"
	"foss-seeder/internal/qbit"
	"foss-seeder/internal/syncer"
)

func newTestServer(t *testing.T, feedURLs []string, separateTabs bool, qbitHost string) (*Server, *config.Config, *logger.Logger) {
	t.Helper()
	tempDir := t.TempDir()
	configPath := filepath.Join(tempDir, "config.json")
	t.Setenv("CONFIG_PATH", configPath)

	cfg := config.LoadConfig()
	if err := cfg.UpdateSettings(qbitHost, "admin", "secret", "foss", "/downloads", feedURLs, 600, true, separateTabs, "immediate"); err != nil {
		t.Fatalf("UpdateSettings failed: %v", err)
	}

	log := logger.New(100)
	qClient, err := qbit.NewClient(qbitHost, "admin", "secret")
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}
	sEngine := syncer.New(cfg, feed.NewClient(), qClient, log)
	srv, err := NewServer(cfg, sEngine, qClient, log)
	if err != nil {
		t.Fatalf("NewServer failed: %v", err)
	}
	return srv, cfg, log
}

func makeRSSServer(t *testing.T, hits *atomic.Int32, titles ...string) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits != nil {
			hits.Add(1)
		}
		w.Header().Set("Content-Type", "application/xml")
		var sb strings.Builder
		sb.WriteString(`<?xml version="1.0" encoding="UTF-8"?><rss version="2.0"><channel><title>Test</title>`)
		for _, title := range titles {
			slug := createSlug(title)
			sb.WriteString(`<item><title>`)
			sb.WriteString(title)
			sb.WriteString(`</title><guid>`)
			sb.WriteString(slug)
			sb.WriteString(`</guid><enclosure url="https://example.com/`)
			sb.WriteString(slug)
			sb.WriteString(`.torrent" type="application/x-bittorrent"/></item>`)
		}
		sb.WriteString(`</channel></rss>`)
		_, _ = w.Write([]byte(sb.String()))
	}))
}

func TestIndexUnifiedAndSeparateFeedTabs(t *testing.T) {
	ts1 := makeRSSServer(t, nil, "Alpine Linux 3.23.3 - Standard (x86_64)")
	defer ts1.Close()
	ts2 := makeRSSServer(t, nil, "Debian 13.6.0 - Netinst (amd64)")
	defer ts2.Close()

	// Unified mode
	srv, _, _ := newTestServer(t, []string{ts1.URL, ts2.URL}, false, "http://127.0.0.1:1")
	req := httptest.NewRequest(http.MethodGet, "/", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("GET / unified status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if strings.Contains(body, `id="feed-container"`) {
		t.Errorf("unexpected legacy duplicate id='feed-container' in unified mode")
	}
	if !strings.Contains(body, `id="feed-filters-all"`) || !strings.Contains(body, `id="feed-results-all"`) {
		t.Errorf("expected feed-filters-all and feed-results-all in unified mode")
	}
	if !strings.Contains(body, `hx-swap="outerHTML"`) {
		t.Errorf("expected hx-swap='outerHTML' in rendered HTML")
	}

	// Separate tabs mode
	srv2, _, _ := newTestServer(t, []string{ts1.URL, ts2.URL}, true, "http://127.0.0.1:1")
	req2 := httptest.NewRequest(http.MethodGet, "/", nil)
	w2 := httptest.NewRecorder()
	srv2.ServeHTTP(w2, req2)

	if w2.Code != http.StatusOK {
		t.Fatalf("GET / separate tabs status = %d, want 200", w2.Code)
	}
	body2 := w2.Body.String()
	if strings.Contains(body2, `id="feed-container"`) {
		t.Errorf("unexpected duplicate id='feed-container' in separate tabs mode")
	}
	if !strings.Contains(body2, `id="feed-filters-feed-0"`) || !strings.Contains(body2, `id="feed-results-feed-0"`) {
		t.Errorf("expected tab 0 pre-rendered with feed-filters-feed-0 and feed-results-feed-0")
	}
	if strings.Contains(body2, `hx-trigger="load"`) {
		t.Errorf("did not expect eager hx-trigger='load' on separate feed tabs")
	}
	if !strings.Contains(body2, `data-loaded="false"`) {
		t.Errorf("expected lazy data-loaded='false' on secondary feed tab")
	}
}

func TestHandleToggleRuleRoutingAndFilters(t *testing.T) {
	ts := makeRSSServer(t, nil, "Alpine Linux 3.23.3 - Standard (x86_64)", "Debian 13.6.0 - Netinst (amd64)")
	defer ts.Close()

	srv, cfg, _ := newTestServer(t, []string{ts.URL}, false, "http://127.0.0.1:1")
	_ = cfg.SetRule(config.TargetRule{
		Key:        "alpine-rule",
		Name:       "Alpine",
		TitleRegex: "Alpine Linux",
		Enabled:    true,
		AutoPurge:  true,
	})

	// Populate cache
	_, _ = srv.syncer.GetCachedFeed(context.Background(), true)

	// 1. Toggle from Rules tab (HX-Current-URL is just "/", no "rules" substring!)
	reqRules := httptest.NewRequest(http.MethodPost, "/api/rules/toggle?key=alpine-rule&view=rules", nil)
	reqRules.Header.Set("HX-Target", "rules-container")
	reqRules.Header.Set("HX-Current-URL", "http://localhost:7474/")
	wRules := httptest.NewRecorder()
	srv.ServeHTTP(wRules, reqRules)

	if wRules.Code != http.StatusOK {
		t.Fatalf("toggle from rules status = %d", wRules.Code)
	}
	if !strings.Contains(wRules.Body.String(), `id="rules-container"`) {
		t.Errorf("expected rules_list HTML when toggling from rules tab, got: %s", wRules.Body.String()[:min(len(wRules.Body.String()), 200)])
	}
	if strings.Contains(wRules.Body.String(), `id="feed-results-`) {
		t.Errorf("did not expect feed_results HTML when toggling from rules tab")
	}
	if cfg.Get().Rules["alpine-rule"].Enabled {
		t.Errorf("expected rule to be toggled to disabled")
	}

	// 2. Toggle from Feed tab with query and filter
	form := url.Values{}
	form.Set("q", "Alpine")
	form.Set("feed_filter", ts.URL)
	form.Set("scope", "all")
	form.Set("items_only", "true")
	reqFeed := httptest.NewRequest(http.MethodPost, "/api/rules/toggle?key=alpine-rule&view=feed&items_only=true", strings.NewReader(form.Encode()))
	reqFeed.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	reqFeed.Header.Set("HX-Target", "feed-results-all")
	wFeed := httptest.NewRecorder()
	srv.ServeHTTP(wFeed, reqFeed)

	if wFeed.Code != http.StatusOK {
		t.Fatalf("toggle from feed status = %d", wFeed.Code)
	}
	bodyFeed := wFeed.Body.String()
	if !strings.Contains(bodyFeed, `id="feed-results-all"`) {
		t.Errorf("expected feed-results-all in response")
	}
	if strings.Contains(bodyFeed, `id="feed-filters-all"`) {
		t.Errorf("did not expect search filter bar in items_only response")
	}
	if !strings.Contains(bodyFeed, "Alpine Linux") || strings.Contains(bodyFeed, "Debian") {
		t.Errorf("expected query filter 'Alpine' to be preserved")
	}
	if !cfg.Get().Rules["alpine-rule"].Enabled {
		t.Errorf("expected rule to be toggled back to enabled")
	}
}

func TestHandlePartialFeedItemsOnlyAndScope(t *testing.T) {
	ts := makeRSSServer(t, nil, "Alpine Linux 3.23.3 - Standard (x86_64)")
	defer ts.Close()

	srv, _, _ := newTestServer(t, []string{ts.URL}, true, "http://127.0.0.1:1")
	req := httptest.NewRequest(http.MethodGet, "/partials/feed?items_only=true&scope=feed-1&feed_url="+url.QueryEscape(ts.URL), nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, `id="feed-results-feed-1"`) {
		t.Errorf("expected id='feed-results-feed-1'")
	}
	if strings.Contains(body, `<input`) && strings.Contains(body, `name="q"`) {
		t.Errorf("did not expect search input in items_only response")
	}
}

func TestHandlePartialStatusDoesNotFetchFeed(t *testing.T) {
	var hits atomic.Int32
	ts := makeRSSServer(t, &hits, "Alpine Linux 3.23.3 - Standard (x86_64)")
	defer ts.Close()

	srv, _, _ := newTestServer(t, []string{ts.URL}, false, "http://127.0.0.1:1")

	start := time.Now()
	req := httptest.NewRequest(http.MethodGet, "/partials/status", nil)
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)
	elapsed := time.Since(start)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	if hits.Load() != 0 {
		t.Errorf("expected /partials/status not to hit RSS feed server, got %d hits", hits.Load())
	}
	if elapsed > 2*time.Second {
		t.Errorf("expected /partials/status to be instant, took %v", elapsed)
	}
}

func TestAddRuleFromFeedAndTrackAllDoNotBlockOnQbit(t *testing.T) {
	// Blackhole-like slow qBittorrent server that waits 3s per request
	slowQbit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(3 * time.Second):
		case <-r.Context().Done():
		}
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer slowQbit.Close()

	ts := makeRSSServer(t, nil, "Alpine Linux 3.23.3 - Standard (x86_64)", "Debian 13.6.0 - Netinst (amd64)")
	defer ts.Close()

	srv, cfg, _ := newTestServer(t, []string{ts.URL}, false, slowQbit.URL)
	_, _ = srv.syncer.GetCachedFeed(context.Background(), true)

	// add-from-feed should return fast even with slow qBittorrent
	form1 := url.Values{}
	form1.Set("title", "Alpine Linux 3.23.3 - Standard (x86_64)")
	form1.Set("torrent_url", "https://example.com/alpine.torrent")
	form1.Set("item_feed_url", ts.URL)
	form1.Set("selected_feed", "")
	form1.Set("items_only", "true")
	form1.Set("scope", "all")

	start := time.Now()
	req1 := httptest.NewRequest(http.MethodPost, "/api/rules/add-from-feed", strings.NewReader(form1.Encode()))
	req1.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w1 := httptest.NewRecorder()
	srv.ServeHTTP(w1, req1)
	if w1.Code != http.StatusOK {
		t.Fatalf("add-from-feed status = %d", w1.Code)
	}
	if time.Since(start) > 1*time.Second {
		t.Errorf("add-from-feed blocked on qBittorrent: %v", time.Since(start))
	}

	// track-all should return fast even with slow qBittorrent
	form2 := url.Values{}
	form2.Set("items_only", "true")
	form2.Set("scope", "all")
	start2 := time.Now()
	req2 := httptest.NewRequest(http.MethodPost, "/api/feed/track-all", strings.NewReader(form2.Encode()))
	req2.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w2 := httptest.NewRecorder()
	srv.ServeHTTP(w2, req2)
	if w2.Code != http.StatusOK {
		t.Fatalf("track-all status = %d", w2.Code)
	}
	if time.Since(start2) > 1*time.Second {
		t.Errorf("track-all blocked on qBittorrent: %v", time.Since(start2))
	}

	if len(cfg.Get().Rules) != 2 {
		t.Errorf("expected 2 rules saved, got %d", len(cfg.Get().Rules))
	}
}

func TestHandleTestQbitConnectionUsesFormValuesAndEscapesHTML(t *testing.T) {
	mockQbit := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = w.Write([]byte("Ok."))
			return
		}
		if r.URL.Path == "/api/v2/app/version" {
			_, _ = w.Write([]byte("<script>alert(1)</script>"))
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer mockQbit.Close()

	// Saved config points to an unreachable port; form submits mockQbit.URL
	srv, _, _ := newTestServer(t, nil, false, "http://127.0.0.1:1")

	form := url.Values{}
	form.Set("qbit_host", mockQbit.URL)
	form.Set("qbit_user", "admin")
	form.Set("qbit_pass", "custompass")

	req := httptest.NewRequest(http.MethodPost, "/api/qbit/test", strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	srv.ServeHTTP(w, req)

	if w.Code != http.StatusOK {
		t.Fatalf("status = %d, want 200", w.Code)
	}
	body := w.Body.String()
	if !strings.Contains(body, "Connected") {
		t.Errorf("expected Connected using form values, got: %s", body)
	}
	if strings.Contains(body, "<script>") {
		t.Errorf("expected HTML escaping of version/error message, got: %s", body)
	}
}

func TestLogStreamSSEFlushesEventsAndClosesOnShutdown(t *testing.T) {
	srv, _, log := newTestServer(t, nil, false, "http://127.0.0.1:1")
	ts := httptest.NewServer(srv)
	defer ts.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, ts.URL+"/api/logs/stream", nil)
	if err != nil {
		t.Fatalf("NewRequest failed: %v", err)
	}

	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/logs/stream failed: %v", err)
	}
	defer resp.Body.Close()

	if ct := resp.Header.Get("Content-Type"); !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("Content-Type = %q, want text/event-stream", ct)
	}

	reader := bufio.NewReader(resp.Body)
	firstLine, err := reader.ReadString('\n')
	if err != nil {
		t.Fatalf("failed reading initial SSE comment: %v", err)
	}
	if !strings.HasPrefix(firstLine, ": connected") {
		t.Errorf("expected initial ': connected' comment, got %q", firstLine)
	}

	// Emit a log event and verify delivery
	log.Info("hello sse test")

	var gotPayload string
	for i := 0; i < 10; i++ {
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("error reading SSE line: %v", err)
		}
		if strings.HasPrefix(line, "data: ") {
			gotPayload = strings.TrimSpace(strings.TrimPrefix(line, "data: "))
			break
		}
	}
	if gotPayload == "" {
		t.Fatalf("did not receive SSE data event")
	}

	var entry logger.LogEntry
	if err := json.Unmarshal([]byte(gotPayload), &entry); err != nil {
		t.Fatalf("invalid SSE JSON %q: %v", gotPayload, err)
	}
	if entry.Message != "hello sse test" {
		t.Errorf("entry.Message = %q, want 'hello sse test'", entry.Message)
	}

	// Closing server should unblock SSE handler promptly
	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			if _, err := reader.ReadString('\n'); err != nil {
				return
			}
		}
	}()

	srv.Close()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Errorf("SSE stream did not close promptly after srv.Close()")
	}
}

func TestRulesTabBadgeShowsTotalCount(t *testing.T) {
	srv, cfg, _ := newTestServer(t, nil, false, "http://127.0.0.1:1")
	if err := cfg.SetRules([]config.TargetRule{
		{Key: "enabled-rule", Name: "Enabled", TitleRegex: "Enabled", Enabled: true, AutoPurge: true},
		{Key: "disabled-rule", Name: "Disabled", TitleRegex: "Disabled", Enabled: false, AutoPurge: true},
	}); err != nil {
		t.Fatalf("SetRules failed: %v", err)
	}

	for _, path := range []string{"/", "/partials/status"} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		w := httptest.NewRecorder()
		srv.ServeHTTP(w, req)

		if w.Code != http.StatusOK {
			t.Fatalf("GET %s status = %d, want 200", path, w.Code)
		}
		body := w.Body.String()
		if !strings.Contains(body, "1 / 2") {
			t.Errorf("GET %s expected status bar count '1 / 2'", path)
		}
		if !strings.Contains(body, `id="tab-badge-rules"`) || !strings.Contains(body, `title="1 active / 2 total">2</span>`) {
			t.Errorf("GET %s expected #tab-badge-rules to display total count 2 with tooltip '1 active / 2 total'", path)
		}
	}
}
