package qbit

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestPersistentUnauthorizedDoesNotRecurseInfinitely(t *testing.T) {
	var loginCalls atomic.Int32
	var infoCalls atomic.Int32
	var addCalls atomic.Int32
	var delCalls atomic.Int32
	var verCalls atomic.Int32
	var toggleCalls atomic.Int32

	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/api/v2/auth/login":
			loginCalls.Add(1)
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("Ok."))
		case "/api/v2/torrents/info":
			infoCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case "/api/v2/torrents/add":
			addCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case "/api/v2/torrents/delete":
			delCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case "/api/v2/app/version":
			verCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		case "/api/v2/torrents/toggleSequentialDownload":
			toggleCalls.Add(1)
			w.WriteHeader(http.StatusForbidden)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer ts.Close()

	c, err := NewClient(ts.URL, "admin", "secret")
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx := context.Background()

	if _, err := c.GetTorrents(ctx, "foss"); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("GetTorrents expected unauthorized error, got: %v", err)
	}
	if infoCalls.Load() != 2 {
		t.Errorf("GetTorrents expected 2 attempts (1 initial + 1 retry), got %d", infoCalls.Load())
	}

	if err := c.AddTorrent(ctx, "http://example.com/a.torrent", "foss", "/dl", nil, true); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("AddTorrent expected unauthorized error, got: %v", err)
	}
	if addCalls.Load() != 2 {
		t.Errorf("AddTorrent expected 2 attempts, got %d", addCalls.Load())
	}

	if err := c.DeleteTorrent(ctx, "abc123", false); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("DeleteTorrent expected unauthorized error, got: %v", err)
	}
	if delCalls.Load() != 2 {
		t.Errorf("DeleteTorrent expected 2 attempts, got %d", delCalls.Load())
	}

	if _, err := c.CheckHealth(ctx); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("CheckHealth expected unauthorized error, got: %v", err)
	}
	if verCalls.Load() != 2 {
		t.Errorf("CheckHealth expected 2 attempts, got %d", verCalls.Load())
	}

	if err := c.ToggleSequentialDownload(ctx, "abc123"); err == nil || !strings.Contains(err.Error(), "unauthorized") {
		t.Errorf("ToggleSequentialDownload expected unauthorized error, got: %v", err)
	}
	if toggleCalls.Load() != 2 {
		t.Errorf("ToggleSequentialDownload expected 2 attempts, got %d", toggleCalls.Load())
	}
}

func TestPostRequestsIncludeRefererHeader(t *testing.T) {
	var referers []string
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost {
			referers = append(referers, r.Header.Get("Referer"))
		}
		if r.URL.Path == "/api/v2/auth/login" {
			_, _ = w.Write([]byte("Ok."))
			return
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	c, err := NewClient(ts.URL, "admin", "secret")
	if err != nil {
		t.Fatalf("NewClient failed: %v", err)
	}

	ctx := context.Background()
	_ = c.AddTorrent(ctx, "http://example.com/a.torrent", "foss", "/dl", nil, true)
	_ = c.DeleteTorrent(ctx, "abc", false)
	_ = c.ToggleSequentialDownload(ctx, "abc")

	if len(referers) != 4 { // login + add + delete + toggle
		t.Fatalf("expected 4 POST requests, got %d", len(referers))
	}
	for i, ref := range referers {
		if ref == "" {
			t.Errorf("POST request %d missing Referer header", i)
		}
	}
}
