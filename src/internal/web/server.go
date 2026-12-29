package web

import (
	"context"
	"fmt"
	"html/template"
	"io/fs"
	"net/http"
	"regexp"
	"sort"
	"strings"
	"sync"

	"foss-seeder/internal/config"
	"foss-seeder/internal/feed"
	"foss-seeder/internal/logger"
	"foss-seeder/internal/qbit"
	"foss-seeder/internal/syncer"
	webassets "foss-seeder/web"

	"github.com/go-chi/chi/v5"
	"github.com/go-chi/chi/v5/middleware"
)

type Server struct {
	cfg        *config.Config
	syncer     *syncer.Syncer
	qbit       *qbit.Client
	log        *logger.Logger
	router     chi.Router
	templates  *template.Template
	shutdownCh chan struct{}
	closeOnce  sync.Once
}

func (s *Server) Close() {
	s.closeOnce.Do(func() {
		close(s.shutdownCh)
	})
}

type FeedItemView struct {
	Item            feed.Item
	IsTracked       bool
	MatchingRuleKey string
	RuleEnabled     bool
}

type FeedData struct {
	ScopeID          string
	Query            string
	SelectedFeed     string
	FeedInfos        []syncer.FeedInfo
	SeparateFeedTabs bool
	Items            []FeedItemView
	TotalSize        int64
	UntrackedCount   int
	ErrorMsg         string
}

type RuleItemView struct {
	config.TargetRule
	CurrentVersion string
	LatestVersion  string
	TorrentName    string
	IsActive       bool
}

type RulesData struct {
	Rules     map[string]RuleItemView
	FeedInfos []syncer.FeedInfo
}

type TorrentsData struct {
	Category string
	Torrents []qbit.Torrent
	ErrorMsg string
}

type IndexData struct {
	Config       *config.Config
	Status       syncer.Status
	FeedInfos    []syncer.FeedInfo
	FeedData     FeedData
	RulesData    RulesData
	TorrentsData TorrentsData
	Logs         []logger.LogEntry
}

func NewServer(cfg *config.Config, s *syncer.Syncer, q *qbit.Client, l *logger.Logger) (*Server, error) {
	tmplFuncs := template.FuncMap{
		"formatBytes": func(b int64) string {
			const unit = 1024
			if b < unit {
				return fmt.Sprintf("%d B", b)
			}
			div, exp := int64(unit), 0
			for n := b / unit; n >= unit; n /= unit {
				div *= unit
				exp++
			}
			return fmt.Sprintf("%.1f %cB", float64(b)/float64(div), "KMGTPE"[exp])
		},
		"multiply": func(a, b float64) float64 {
			return a * b
		},
		"feedDisplayName": feed.FeedDisplayName,
		"sub":             func(a, b int) int { return a - b },
		"add":             func(a, b int) int { return a + b },
	}

	tmpl, err := template.New("").Funcs(tmplFuncs).ParseFS(webassets.Assets, "templates/*.html", "templates/partials/*.html")
	if err != nil {
		return nil, fmt.Errorf("failed to parse embedded templates: %w", err)
	}

	srv := &Server{
		cfg:        cfg,
		syncer:     s,
		qbit:       q,
		log:        l,
		templates:  tmpl,
		shutdownCh: make(chan struct{}),
	}

	srv.setupRoutes()
	return srv, nil
}

func (s *Server) setupRoutes() {
	r := chi.NewRouter()

	r.Use(middleware.RequestID)
	r.Use(middleware.RealIP)
	r.Use(middleware.Recoverer)

	// Static Files from embedded FS
	staticFS, err := fs.Sub(webassets.Assets, "static")
	if err == nil {
		r.Handle("/static/*", http.StripPrefix("/static/", http.FileServer(http.FS(staticFS))))
	}

	// Web UI & Partials
	r.Get("/", s.handleIndex)
	r.Get("/partials/status", s.handlePartialStatus)
	r.Get("/partials/feed", s.handlePartialFeed)
	r.Get("/partials/rules", s.handlePartialRules)
	r.Get("/partials/torrents", s.handlePartialTorrents)

	// API & Actions
	r.Post("/api/sync", s.handleSync)
	r.Post("/api/rules/toggle", s.handleToggleRule)
	r.Post("/api/rules/toggle-autopurge", s.handleToggleAutoPurge)
	r.Post("/api/rules/add", s.handleAddRule)
	r.Post("/api/rules/add-from-feed", s.handleAddRuleFromFeed)
	r.Post("/api/rules/delete", s.handleDeleteRule)
	r.Post("/api/feed/track-all", s.handleTrackAll)
	r.Post("/api/feed/download-all", s.handleTrackAll)
	r.Post("/api/torrents/delete", s.handleDeleteTorrent)
	r.Post("/api/settings", s.handleSaveSettings)
	r.Post("/api/settings/toggle-tabs", s.handleToggleSeparateFeedTabs)
	r.Post("/api/qbit/test", s.handleTestQbitConnection)
	r.Get("/api/logs/stream", s.handleLogStream)

	s.router = r
}

func (s *Server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	s.router.ServeHTTP(w, r)
}

var safeScopeRegex = regexp.MustCompile(`[^a-zA-Z0-9_-]+`)

func sanitizeScopeID(scope string) string {
	clean := safeScopeRegex.ReplaceAllString(strings.TrimSpace(scope), "-")
	clean = strings.Trim(clean, "-")
	if clean == "" {
		return "all"
	}
	return clean
}

func resolveScopeID(cfg *config.Config, feedInfos []syncer.FeedInfo, selectedFeed, explicitScope string) string {
	if explicitScope != "" {
		return sanitizeScopeID(explicitScope)
	}
	if cfg != nil && cfg.SeparateFeedTabs {
		for i, fi := range feedInfos {
			if fi.URL == selectedFeed {
				return fmt.Sprintf("feed-%d", i)
			}
		}
		if selectedFeed == "" && len(feedInfos) > 0 {
			return "feed-0"
		}
	}
	return "all"
}

func (s *Server) buildFeedData(ctx context.Context, query string, selectedFeed string, forceRefresh bool, explicitScope string) (FeedData, error) {
	cfg := s.cfg.Get()
	feedItems, err := s.syncer.GetCachedFeed(ctx, forceRefresh)
	feedInfos := s.syncer.GetFeedInfosCached()
	scopeID := resolveScopeID(cfg, feedInfos, selectedFeed, explicitScope)
	if err != nil {
		return FeedData{
			ScopeID:          scopeID,
			Query:            query,
			SelectedFeed:     selectedFeed,
			FeedInfos:        feedInfos,
			SeparateFeedTabs: cfg.SeparateFeedTabs,
		}, err
	}

	// Compile active regexes sorted by key for deterministic matching
	type rulePattern struct {
		key     string
		feedURL string
		enabled bool
		regex   *regexp.Regexp
	}
	keys := make([]string, 0, len(cfg.Rules))
	for k := range cfg.Rules {
		keys = append(keys, k)
	}
	sort.Strings(keys)

	patterns := make([]rulePattern, 0, len(keys))
	for _, k := range keys {
		r := cfg.Rules[k]
		if p, err := regexp.Compile("(?i)" + r.TitleRegex); err == nil {
			patterns = append(patterns, rulePattern{key: k, feedURL: r.FeedURL, enabled: r.Enabled, regex: p})
		}
	}

	qLower := strings.ToLower(strings.TrimSpace(query))
	var items []FeedItemView
	var totalSize int64
	var untrackedCount int

	for _, item := range feedItems {
		// Filter by feed if selected
		if selectedFeed != "" && selectedFeed != "all" && item.SourceFeedURL != selectedFeed {
			continue
		}

		if qLower != "" && !strings.Contains(strings.ToLower(item.Title), qLower) && !strings.Contains(strings.ToLower(item.Description), qLower) {
			continue
		}

		view := FeedItemView{Item: item}
		for _, rp := range patterns {
			// If rule is tied to a feed, only mark tracked if item is from that feed
			if rp.feedURL != "" && item.SourceFeedURL != "" && item.SourceFeedURL != rp.feedURL {
				continue
			}
			if rp.regex.MatchString(item.Title) {
				view.IsTracked = true
				view.MatchingRuleKey = rp.key
				view.RuleEnabled = rp.enabled
				break
			}
		}

		totalSize += item.Size
		if !view.IsTracked {
			untrackedCount++
		}

		items = append(items, view)
	}

	return FeedData{
		ScopeID:          scopeID,
		Query:            query,
		SelectedFeed:     selectedFeed,
		FeedInfos:        feedInfos,
		SeparateFeedTabs: cfg.SeparateFeedTabs,
		Items:            items,
		TotalSize:        totalSize,
		UntrackedCount:   untrackedCount,
	}, nil
}
