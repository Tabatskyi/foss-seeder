package web

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"html"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"

	"foss-seeder/internal/config"
	"foss-seeder/internal/feed"
	"foss-seeder/internal/qbit"
	"foss-seeder/internal/syncer"
)

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

func slicesEqual(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func (s *Server) render(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

// renderWithOOB renders the primary template, then appends OOB fragments
// (status bar + tab badges) so multiple panels update in one response.
func (s *Server) renderWithOOB(w http.ResponseWriter, name string, data any) {
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, name, data); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}

	// Append OOB status bar
	status := s.syncer.Status()
	var oobBuf bytes.Buffer
	_ = s.templates.ExecuteTemplate(&oobBuf, "status_bar.html", map[string]any{
		"Status": status,
	})
	// Inject hx-swap-oob="outerHTML" attribute into the rendered status bar
	oobHTML := strings.Replace(oobBuf.String(),
		`id="status-bar"`,
		`id="status-bar" hx-swap-oob="outerHTML"`,
		1)
	buf.WriteString(oobHTML)

	// Append OOB tab badges using cached snapshot (no network I/O)
	cfg := s.cfg.Get()
	feedInfos := s.syncer.GetFeedInfosCached()
	_ = s.templates.ExecuteTemplate(&buf, "tab_badges.html", map[string]any{
		"Status":           status,
		"FeedInfos":        feedInfos,
		"SeparateFeedTabs": cfg.SeparateFeedTabs,
	})

	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) handleIndex(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()
	cfg := s.cfg.Get()
	feedInfos := s.syncer.GetFeedInfos(ctx)

	var feedData FeedData
	if cfg.SeparateFeedTabs && len(feedInfos) > 0 {
		feedData, _ = s.buildFeedData(ctx, "", feedInfos[0].URL, false, "feed-0")
	} else {
		feedData, _ = s.buildFeedData(ctx, "", "", false, "all")
	}

	qbitCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	torrents, torrentsErr := s.qbit.GetTorrents(qbitCtx, cfg.QbitCategory)
	cancel()

	torrentsData := TorrentsData{
		Category: cfg.QbitCategory,
		Torrents: torrents,
	}
	if torrentsErr != nil {
		torrentsData.ErrorMsg = fmt.Sprintf("Unable to fetch torrents from qBittorrent: %v", torrentsErr)
	}

	status := s.syncer.Status()

	data := IndexData{
		Config:       cfg,
		Status:       status,
		FeedInfos:    feedInfos,
		FeedData:     feedData,
		RulesData:    s.buildRulesDataWithTorrents(cfg, feedInfos, torrents),
		TorrentsData: torrentsData,
		Logs:         s.log.History(),
	}

	s.render(w, "index.html", data)
}

func (s *Server) handlePartialStatus(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	status := s.syncer.Status()
	feedInfos := s.syncer.GetFeedInfosCached()
	var buf bytes.Buffer
	if err := s.templates.ExecuteTemplate(&buf, "status_bar.html", map[string]any{
		"Status": status,
	}); err != nil {
		http.Error(w, err.Error(), http.StatusInternalServerError)
		return
	}
	_ = s.templates.ExecuteTemplate(&buf, "tab_badges.html", map[string]any{
		"Status":           status,
		"FeedInfos":        feedInfos,
		"SeparateFeedTabs": cfg.SeparateFeedTabs,
	})
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	_, _ = buf.WriteTo(w)
}

func (s *Server) handlePartialFeed(w http.ResponseWriter, r *http.Request) {
	query := r.URL.Query().Get("q")
	feedURL := firstNonEmpty(r.URL.Query().Get("feed_url"), r.URL.Query().Get("feed_filter"))
	refresh := r.URL.Query().Get("refresh") == "true"
	itemsOnly := r.URL.Query().Get("items_only") == "true"
	scope := r.URL.Query().Get("scope")

	feedData, err := s.buildFeedData(r.Context(), query, feedURL, refresh, scope)
	if err != nil {
		feedData.ErrorMsg = fmt.Sprintf("Error loading feed: %v", err)
	} else if refresh && s.cfg.Get().SyncMode != "scheduled" {
		s.syncer.SyncIfImmediate(r.Context())
	}

	tmplName := "feed_list.html"
	if itemsOnly {
		tmplName = "feed_results.html"
	}
	s.renderWithOOB(w, tmplName, feedData)
}

func (s *Server) handlePartialRules(w http.ResponseWriter, r *http.Request) {
	cfg := s.cfg.Get()
	feedInfos := s.syncer.GetFeedInfosCached()
	s.renderWithOOB(w, "rules_list.html", s.buildRulesData(r.Context(), cfg, feedInfos))
}

func (s *Server) handlePartialTorrents(w http.ResponseWriter, r *http.Request) {
	qbitCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	cfg := s.cfg.Get()
	torrents, err := s.qbit.GetTorrents(qbitCtx, cfg.QbitCategory)

	data := TorrentsData{
		Category: cfg.QbitCategory,
		Torrents: torrents,
	}
	if err != nil {
		data.ErrorMsg = fmt.Sprintf("Unable to fetch torrents from qBittorrent: %v", err)
	}
	s.renderWithOOB(w, "torrents_list.html", data)
}

func (s *Server) handleSync(w http.ResponseWriter, r *http.Request) {
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
		defer cancel()
		_ = s.syncer.RunSync(ctx)
	}()

	s.handlePartialStatus(w, r)
}

func (s *Server) handleToggleRule(w http.ResponseWriter, r *http.Request) {
	key := firstNonEmpty(r.URL.Query().Get("key"), r.FormValue("key"))

	if key != "" {
		_, _ = s.cfg.ToggleRule(key)
		s.log.Info("Toggled rule '%s'", key)
	}

	hxTarget := r.Header.Get("HX-Target")
	view := firstNonEmpty(r.URL.Query().Get("view"), r.FormValue("view"))
	isRulesView := view == "rules" || strings.Contains(hxTarget, "rules")

	if isRulesView {
		cfg := s.cfg.Get()
		feedInfos := s.syncer.GetFeedInfosCached()
		s.renderWithOOB(w, "rules_list.html", s.buildRulesData(r.Context(), cfg, feedInfos))
		return
	}

	query := firstNonEmpty(r.URL.Query().Get("q"), r.FormValue("q"))
	selectedFeed := firstNonEmpty(
		r.URL.Query().Get("selected_feed"),
		r.FormValue("selected_feed"),
		r.URL.Query().Get("feed_url"),
		r.FormValue("feed_url"),
		r.URL.Query().Get("feed_filter"),
		r.FormValue("feed_filter"),
	)
	scope := firstNonEmpty(r.URL.Query().Get("scope"), r.FormValue("scope"))
	itemsOnly := r.URL.Query().Get("items_only") == "true" ||
		r.FormValue("items_only") == "true" ||
		strings.HasPrefix(hxTarget, "feed-results-")

	feedData, _ := s.buildFeedData(r.Context(), query, selectedFeed, false, scope)
	tmplName := "feed_list.html"
	if itemsOnly {
		tmplName = "feed_results.html"
	}
	s.renderWithOOB(w, tmplName, feedData)
}

func (s *Server) handleToggleAutoPurge(w http.ResponseWriter, r *http.Request) {
	key := firstNonEmpty(r.URL.Query().Get("key"), r.FormValue("key"))

	if key != "" {
		newState, err := s.cfg.ToggleAutoPurge(key)
		if err == nil {
			s.log.Info("Toggled auto-purge for rule '%s' to %v", key, newState)
		}
	}

	cfg := s.cfg.Get()
	feedInfos := s.syncer.GetFeedInfosCached()
	s.renderWithOOB(w, "rules_list.html", s.buildRulesData(r.Context(), cfg, feedInfos))
}

func (s *Server) handleAddRule(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	key := strings.ToLower(strings.TrimSpace(r.FormValue("key")))
	name := strings.TrimSpace(r.FormValue("name"))
	regexStr := strings.TrimSpace(r.FormValue("title_regex"))
	savePath := strings.TrimSpace(r.FormValue("save_path"))
	autoPurge := r.FormValue("auto_purge") == "true"
	feedURL := strings.TrimSpace(r.FormValue("feed_url"))

	if key == "" || regexStr == "" {
		http.Error(w, "Key and Regex Pattern are required", http.StatusBadRequest)
		return
	}

	if name == "" {
		name = key
	}

	// Validate regex
	if _, err := regexp.Compile(regexStr); err != nil {
		http.Error(w, fmt.Sprintf("Invalid regex: %v", err), http.StatusBadRequest)
		return
	}

	rule := config.TargetRule{
		Key:        key,
		Name:       name,
		TitleRegex: regexStr,
		Enabled:    true,
		SavePath:   savePath,
		AutoPurge:  autoPurge,
		FeedURL:    feedURL,
	}

	_ = s.cfg.SetRule(rule)
	s.log.Success("Added new rule '%s' (%s)", name, key)

	cfg := s.cfg.Get()
	feedInfos := s.syncer.GetFeedInfosCached()
	s.renderWithOOB(w, "rules_list.html", s.buildRulesData(r.Context(), cfg, feedInfos))
}

func (s *Server) handleAddRuleFromFeed(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	title := strings.TrimSpace(r.FormValue("title"))
	if title == "" {
		http.Error(w, "Title is required", http.StatusBadRequest)
		return
	}

	itemFeedURL := strings.TrimSpace(firstNonEmpty(r.FormValue("item_feed_url"), r.FormValue("feed_url")))
	displayName := cleanDisplayName(title)
	if displayName == "" {
		displayName = title
	}
	cfg := s.cfg.Get()
	slug := generateUniqueSlug(cfg.Rules, displayName, itemFeedURL)
	regexPattern := generateSmartRegex(title)

	rule := config.TargetRule{
		Key:        slug,
		Name:       displayName,
		TitleRegex: regexPattern,
		Enabled:    true,
		AutoPurge:  true,
		FeedURL:    itemFeedURL,
	}

	_ = s.cfg.SetRule(rule)
	if itemFeedURL != "" {
		s.log.Success("Auto-created and tracked rule '%s' tied to %s [key: %s, regex: %s]", displayName, feed.FeedDisplayName(itemFeedURL), slug, regexPattern)
	} else {
		s.log.Success("Auto-created and tracked rule '%s' [key: %s, regex: %s]", displayName, slug, regexPattern)
	}

	torrentURL := strings.TrimSpace(r.FormValue("torrent_url"))
	if cfg.SyncMode != "scheduled" {
		category := cfg.QbitCategory
		savePath := cfg.SavePath
		seqDl := cfg.SequentialDownload
		autoPurge := rule.AutoPurge
		go func() {
			bgCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
			defer cancel()
			if torrentURL != "" {
				if err := s.qbit.AddTorrent(bgCtx, torrentURL, category, savePath, nil, seqDl); err != nil {
					s.log.Error("[%s] Failed to queue torrent in qBittorrent: %v", slug, err)
				} else {
					s.log.Success("[%s] Queued release in qBittorrent", slug)
				}
			}
			if autoPurge {
				s.syncer.SyncIfImmediate(bgCtx)
			}
		}()
	}

	query := r.FormValue("q")
	selectedFeed := firstNonEmpty(r.FormValue("selected_feed"), r.FormValue("feed_filter"))
	scope := r.FormValue("scope")
	itemsOnly := r.FormValue("items_only") == "true" || strings.HasPrefix(r.Header.Get("HX-Target"), "feed-results-")

	feedData, _ := s.buildFeedData(r.Context(), query, selectedFeed, false, scope)
	tmplName := "feed_list.html"
	if itemsOnly {
		tmplName = "feed_results.html"
	}
	s.renderWithOOB(w, tmplName, feedData)
}

func (s *Server) handleTrackAll(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	ctx := r.Context()
	query := r.FormValue("q")
	selectedFeed := firstNonEmpty(r.FormValue("selected_feed"), r.FormValue("feed_url"), r.FormValue("feed_filter"))
	scope := r.FormValue("scope")
	itemsOnly := r.FormValue("items_only") == "true" || strings.HasPrefix(r.Header.Get("HX-Target"), "feed-results-")

	feedData, err := s.buildFeedData(ctx, query, selectedFeed, false, scope)
	if err != nil {
		feedData.ErrorMsg = fmt.Sprintf("Error loading feed: %v", err)
		tmplName := "feed_list.html"
		if itemsOnly {
			tmplName = "feed_results.html"
		}
		s.renderWithOOB(w, tmplName, feedData)
		return
	}

	cfg := s.cfg.Get()
	var newRules []config.TargetRule
	type pendingTorrent struct {
		slug string
		url  string
	}
	var toQueue []pendingTorrent

	for _, item := range feedData.Items {
		if item.IsTracked || item.Item.TorrentURL == "" {
			continue
		}

		displayName := cleanDisplayName(item.Item.Title)
		if displayName == "" {
			displayName = item.Item.Title
		}
		slug := generateUniqueSlug(cfg.Rules, displayName, item.Item.SourceFeedURL)
		regexPattern := generateSmartRegex(item.Item.Title)

		rule := config.TargetRule{
			Key:        slug,
			Name:       displayName,
			TitleRegex: regexPattern,
			Enabled:    true,
			AutoPurge:  true,
			FeedURL:    item.Item.SourceFeedURL,
		}
		cfg.Rules[slug] = rule
		newRules = append(newRules, rule)
		toQueue = append(toQueue, pendingTorrent{slug: slug, url: item.Item.TorrentURL})
	}

	if len(newRules) > 0 {
		_ = s.cfg.SetRules(newRules)
		s.log.Success("Auto-created %d tracking rule(s)", len(newRules))
	}

	if cfg.SyncMode != "scheduled" && len(toQueue) > 0 {
		category := cfg.QbitCategory
		savePath := cfg.SavePath
		seqDl := cfg.SequentialDownload
		go func(items []pendingTorrent) {
			bgCtx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
			defer cancel()
			addedCount := 0
			failCount := 0
			for _, pt := range items {
				if err := s.qbit.AddTorrent(bgCtx, pt.url, category, savePath, nil, seqDl); err != nil {
					failCount++
					s.log.Error("[%s] Failed to queue torrent: %v", pt.slug, err)
				} else {
					addedCount++
				}
			}
			if addedCount > 0 {
				s.log.Success("Queued %d release(s) in qBittorrent", addedCount)
			}
			if failCount > 0 {
				s.log.Warn("Failed to queue %d release(s) in qBittorrent", failCount)
			}
			s.syncer.SyncIfImmediate(bgCtx)
		}(toQueue)
	}

	updatedFeedData, _ := s.buildFeedData(ctx, query, selectedFeed, false, scope)
	tmplName := "feed_list.html"
	if itemsOnly {
		tmplName = "feed_results.html"
	}
	s.renderWithOOB(w, tmplName, updatedFeedData)
}

func (s *Server) handleDeleteRule(w http.ResponseWriter, r *http.Request) {
	key := firstNonEmpty(r.URL.Query().Get("key"), r.FormValue("key"))

	if key != "" {
		_ = s.cfg.DeleteRule(key)
		s.log.Warn("Removed rule '%s'", key)
	}

	cfg := s.cfg.Get()
	feedInfos := s.syncer.GetFeedInfosCached()
	s.renderWithOOB(w, "rules_list.html", s.buildRulesData(r.Context(), cfg, feedInfos))
}

func (s *Server) handleDeleteTorrent(w http.ResponseWriter, r *http.Request) {
	hash := firstNonEmpty(r.URL.Query().Get("hash"), r.FormValue("hash"))
	deleteFiles := firstNonEmpty(r.URL.Query().Get("delete_files"), r.FormValue("delete_files")) == "true"

	if hash != "" {
		err := s.qbit.DeleteTorrent(r.Context(), hash, deleteFiles)
		if err != nil {
			s.log.Error("Failed to delete torrent %s: %v", hash, err)
		} else {
			s.log.Success("Deleted torrent %s (files: %t)", hash, deleteFiles)
		}
	}

	qbitCtx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	cfg := s.cfg.Get()
	torrents, err := s.qbit.GetTorrents(qbitCtx, cfg.QbitCategory)
	data := TorrentsData{
		Category: cfg.QbitCategory,
		Torrents: torrents,
	}
	if err != nil {
		data.ErrorMsg = fmt.Sprintf("Unable to fetch torrents from qBittorrent: %v", err)
	}
	s.renderWithOOB(w, "torrents_list.html", data)
}

func (s *Server) handleToggleSeparateFeedTabs(w http.ResponseWriter, r *http.Request) {
	_, _ = s.cfg.ToggleSeparateFeedTabs()
	w.Header().Set("HX-Refresh", "true")
	w.WriteHeader(http.StatusOK)
}

func (s *Server) handleSaveSettings(w http.ResponseWriter, r *http.Request) {
	if err := r.ParseForm(); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}

	oldCfg := s.cfg.Get()

	qbitHost := strings.TrimSpace(r.FormValue("qbit_host"))
	qbitUser := strings.TrimSpace(r.FormValue("qbit_user"))
	qbitPass := strings.TrimSpace(r.FormValue("qbit_pass"))
	qbitCategory := strings.TrimSpace(r.FormValue("qbit_category"))
	savePath := strings.TrimSpace(r.FormValue("save_path"))

	feedURLsRaw := r.FormValue("feed_urls")
	if feedURLsRaw == "" {
		feedURLsRaw = r.FormValue("feed_url")
	}
	rawLines := strings.FieldsFunc(feedURLsRaw, func(r rune) bool {
		return r == '\n' || r == '\r' || r == ','
	})
	var feedURLs []string
	for _, l := range rawLines {
		if trimmed := strings.TrimSpace(l); trimmed != "" {
			feedURLs = append(feedURLs, trimmed)
		}
	}

	interval, _ := strconv.Atoi(r.FormValue("check_interval"))
	seqDl := r.FormValue("sequential_download") == "true"
	separateFeedTabs := r.FormValue("separate_feed_tabs") == "true"
	syncMode := strings.ToLower(strings.TrimSpace(r.FormValue("sync_mode")))
	if syncMode != "scheduled" {
		syncMode = "immediate"
	}

	err := s.cfg.UpdateSettings(qbitHost, qbitUser, qbitPass, qbitCategory, savePath, feedURLs, interval, seqDl, separateFeedTabs, syncMode)
	if err != nil {
		s.log.Error("Failed to save settings: %v", err)
	} else {
		updatedCfg := s.cfg.Get()
		s.qbit.UpdateCredentials(updatedCfg.QbitHost, updatedCfg.QbitUser, updatedCfg.QbitPass)
		if !slicesEqual(oldCfg.FeedURLs, updatedCfg.FeedURLs) {
			s.syncer.InvalidateFeedCache()
		}
		s.syncer.NotifyConfigChanged()
		s.log.Success("Settings updated successfully")
	}

	// If tab separation or settings changed, refresh page
	if r.Header.Get("HX-Request") == "true" {
		w.Header().Set("HX-Refresh", "true")
	}
	s.handlePartialStatus(w, r)
}

func (s *Server) handleTestQbitConnection(w http.ResponseWriter, r *http.Request) {
	_ = r.ParseForm()
	cfg := s.cfg.Get()

	host := strings.TrimSpace(r.FormValue("qbit_host"))
	if host == "" {
		host = cfg.QbitHost
	}
	user := strings.TrimSpace(r.FormValue("qbit_user"))
	if user == "" {
		user = cfg.QbitUser
	}
	pass := r.FormValue("qbit_pass")
	if pass == "" {
		pass = cfg.QbitPass
	}

	w.Header().Set("Content-Type", "text/html; charset=utf-8")

	testClient, err := qbit.NewClient(host, user, pass)
	if err != nil {
		_, _ = fmt.Fprintf(w, `<span style="color: var(--danger); font-weight: 600;">✗ %s</span>`, html.EscapeString(err.Error()))
		return
	}

	ctx, cancel := context.WithTimeout(r.Context(), 5*time.Second)
	defer cancel()
	ver, err := testClient.CheckHealth(ctx)
	if err == nil {
		_, _ = fmt.Fprintf(w, `<span style="color: var(--success); font-weight: 600;">✓ Connected (v%s)</span>`, html.EscapeString(ver))
	} else {
		_, _ = fmt.Fprintf(w, `<span style="color: var(--danger); font-weight: 600;">✗ %s</span>`, html.EscapeString(err.Error()))
	}
}

func (s *Server) handleLogStream(w http.ResponseWriter, r *http.Request) {
	flusher, ok := w.(http.Flusher)
	if !ok {
		http.Error(w, "Streaming unsupported", http.StatusInternalServerError)
		return
	}

	// Clear the server's global WriteTimeout for this long-lived SSE stream
	rc := http.NewResponseController(w)
	_ = rc.SetWriteDeadline(time.Time{})

	w.Header().Set("Content-Type", "text/event-stream")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")

	// Flush initial comment so EventSource transitions to OPEN immediately
	if _, err := fmt.Fprint(w, ": connected\n\n"); err != nil {
		return
	}
	flusher.Flush()

	ch := s.log.Subscribe()
	defer s.log.Unsubscribe(ch)

	keepalive := time.NewTicker(25 * time.Second)
	defer keepalive.Stop()

	for {
		select {
		case <-r.Context().Done():
			return
		case <-s.shutdownCh:
			return
		case <-keepalive.C:
			if _, err := fmt.Fprint(w, ": keepalive\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case entry, ok := <-ch:
			if !ok {
				return
			}
			data, err := json.Marshal(entry)
			if err != nil {
				continue
			}
			if _, err := fmt.Fprintf(w, "data: %s\n\n", data); err != nil {
				return
			}
			flusher.Flush()
		}
	}
}

var (
	verPattern0  = regexp.MustCompile(`\b\d+-\d+(\.\d+)*\b`)
	verPattern1  = regexp.MustCompile(`\b\d+(\.\d+)+(-\w+)?\b`)
	verPattern2  = regexp.MustCompile(`\b(19|20)\d{2}\d{2}\d{2}(\.\d+)?\b`)
	verPattern3  = regexp.MustCompile(`\b\d{6}\b`)
	multiSpaces  = regexp.MustCompile(`\s{2,}`)
	dupDashes    = regexp.MustCompile(`(\s*-\s*)+`)
	parenPattern = regexp.MustCompile(`\(([^)]+)\)`)
)

func cleanDisplayName(title string) string {
	name := title
	matches := parenPattern.FindAllString(name, -1)
	if len(matches) >= 2 {
		for i := 0; i < len(matches)-1; i++ {
			innerI := strings.Trim(matches[i], "()")
			innerNext := strings.Trim(matches[i+1], "()")
			if matches[i] == matches[i+1] || strings.Contains(strings.ToLower(innerI), strings.ToLower(innerNext)) {
				name = strings.Replace(name, matches[i]+" "+matches[i+1], matches[i], 1)
				name = strings.Replace(name, matches[i]+matches[i+1], matches[i], 1)
			}
		}
	}

	name = verPattern0.ReplaceAllString(name, "")
	name = verPattern1.ReplaceAllString(name, "")
	name = verPattern2.ReplaceAllString(name, "")
	name = verPattern3.ReplaceAllString(name, "")
	name = dupDashes.ReplaceAllString(name, " - ")
	name = strings.TrimSpace(name)
	name = strings.TrimPrefix(name, "- ")
	name = strings.TrimSuffix(name, " -")
	name = multiSpaces.ReplaceAllString(name, " ")
	return strings.TrimSpace(name)
}

func createSlug(s string) string {
	clean := strings.ToLower(s)
	reg := regexp.MustCompile(`[^a-z0-9]+`)
	slug := strings.Trim(reg.ReplaceAllString(clean, "-"), "-")
	if len(slug) > 128 {
		slug = strings.Trim(slug[:128], "-")
	}
	return slug
}

func generateUniqueSlug(existingRules map[string]config.TargetRule, displayName string, feedURL string) string {
	baseSlug := createSlug(displayName)
	slug := baseSlug
	if existing, exists := existingRules[slug]; exists {
		if existing.FeedURL == feedURL {
			return slug
		}
		if feedURL != "" {
			feedSlug := createSlug(feed.FeedDisplayName(feedURL))
			if feedSlug != "" {
				candidate := createSlug(baseSlug + "-" + feedSlug)
				if _, taken := existingRules[candidate]; !taken {
					return candidate
				}
			}
		}
		counter := 2
		for {
			candidate := fmt.Sprintf("%s-%d", baseSlug, counter)
			if _, taken := existingRules[candidate]; !taken {
				return candidate
			}
			counter++
		}
	}
	return slug
}

var (
	smartVerPattern = regexp.MustCompile(`\b\d+(?:-\d+)?(\\\.\d+)+(-\w+)?\b|\b\d+-\d{6,8}(\\\.\d+)?\b|\b(19|20)\d{2}\d{2}\d{2}(\\\.\d+)?\b|\b\d{6,8}(\\\.\d+)?\b`)
)

func generateSmartRegex(title string) string {
	escaped := regexp.QuoteMeta(title)
	smart := smartVerPattern.ReplaceAllString(escaped, `\d+(?:[.\-_]\w+)*`)
	return "^" + smart + "$"
}

var (
	versionRegex      = regexp.MustCompile(`\b\d+-\d+(?:\.\d+)*\b|\b(?:v)?\d+(?:\.\d+)+(?:-(?:rc|beta|alpha|pre|preview|patch|sp|p)\d*)?\b|\b(19|20)\d{2}(?:\.\d+)+\b|\b(19|20)\d{2}\d{2}\d{2}(?:\.\d+)?\b|\b\d{6,8}\b`)
	archSuffixPattern = regexp.MustCompile(`(?i)[-._](?:32[-_]?bit|64[-_]?bit|x86_64|x86|amd64|arm64|aarch64|i386|i686|armhf|armv7|win32|win64).*$`)
)

func extractVersion(s string) string {
	m := versionRegex.FindString(s)
	v := strings.TrimPrefix(m, "v")
	return archSuffixPattern.ReplaceAllString(v, "")
}

func (s *Server) buildRulesData(ctx context.Context, cfg *config.Config, feedInfos []syncer.FeedInfo) RulesData {
	qbitCtx, cancel := context.WithTimeout(ctx, 4*time.Second)
	activeTorrents, _ := s.qbit.GetTorrents(qbitCtx, cfg.QbitCategory)
	cancel()
	return s.buildRulesDataWithTorrents(cfg, feedInfos, activeTorrents)
}

func (s *Server) buildRulesDataWithTorrents(cfg *config.Config, feedInfos []syncer.FeedInfo, activeTorrents []qbit.Torrent) RulesData {
	feedItems := s.syncer.GetCachedFeedSnapshot()

	ruleViews := make(map[string]RuleItemView, len(cfg.Rules))

	for key, rule := range cfg.Rules {
		view := RuleItemView{
			TargetRule: rule,
		}
		view.Name = cleanDisplayName(rule.Name)

		pattern, err := regexp.Compile("(?i)" + rule.TitleRegex)
		var expectedName string

		if err == nil {
			for _, item := range feedItems {
				if rule.FeedURL != "" && item.SourceFeedURL != "" && item.SourceFeedURL != rule.FeedURL {
					continue
				}
				if pattern.MatchString(item.Title) && item.TorrentURL != "" {
					view.LatestVersion = extractVersion(item.Title)
					expectedName = item.ExpectedName
					if expectedName == "" {
						expectedName = feed.ExtractFilenameFromURL(item.TorrentURL)
					}
					if view.LatestVersion == "" && expectedName != "" {
						view.LatestVersion = extractVersion(expectedName)
					}
					break
				}
			}
		}

		var matchingTorrents []qbit.Torrent
		for _, t := range activeTorrents {
			if expectedName != "" && feed.IsSameFamily(t.Name, expectedName) {
				matchingTorrents = append(matchingTorrents, t)
			} else if pattern != nil && pattern.MatchString(t.Name) {
				matchingTorrents = append(matchingTorrents, t)
			}
		}

		if len(matchingTorrents) > 0 {
			view.IsActive = true
			chosenTorrent := matchingTorrents[0]
			for _, t := range matchingTorrents {
				if expectedName != "" && feed.IsTorrentMatching(t.Name, expectedName) {
					chosenTorrent = t
					break
				}
			}
			view.TorrentName = chosenTorrent.Name
			view.CurrentVersion = extractVersion(chosenTorrent.Name)
			if (view.CurrentVersion == "" || (expectedName != "" && feed.IsTorrentMatching(chosenTorrent.Name, expectedName))) && view.LatestVersion != "" {
				view.CurrentVersion = view.LatestVersion
			}
			if view.CurrentVersion == "" {
				view.CurrentVersion = feed.CleanStem(chosenTorrent.Name)
			}
		}

		ruleViews[key] = view
	}

	return RulesData{
		Rules:     ruleViews,
		FeedInfos: feedInfos,
	}
}
