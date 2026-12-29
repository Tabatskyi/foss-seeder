package syncer

import (
	"context"
	"fmt"
	"regexp"
	"strings"
	"sync"
	"time"

	"foss-seeder/internal/config"
	"foss-seeder/internal/feed"
	"foss-seeder/internal/logger"
	"foss-seeder/internal/qbit"
)

type FeedInfo struct {
	URL      string `json:"url"`
	Name     string `json:"name"`
	Priority int    `json:"priority"`
	Count    int    `json:"count"`
}

type Status struct {
	LastSyncTime     time.Time `json:"last_sync_time"`
	NextSyncTime     time.Time `json:"next_sync_time"`
	IsSyncing        bool      `json:"is_syncing"`
	LastError        string    `json:"last_error"`
	ActiveRulesCount int       `json:"active_rules_count"`
	TotalRulesCount  int       `json:"total_rules_count"`
	CachedFeedCount  int       `json:"cached_feed_count"`
	QbitStatus       string    `json:"qbit_status"`
	QbitVersion      string    `json:"qbit_version"`
}

type Syncer struct {
	cfg             *config.Config
	feedClient      *feed.Client
	qbitClient      *qbit.Client
	sizeResolver    *feed.SizeResolver
	log             *logger.Logger
	mu              sync.Mutex
	feedFetchMu     sync.Mutex
	statusMu        sync.RWMutex
	lastSync        time.Time
	lastError       string
	isSyncing       bool
	feedRefreshing  bool
	cachedFeed      []feed.Item
	feedUpdated     time.Time
	qbitVersion     string
	qbitOnline      bool
	scheduleResetCh chan struct{}
}

func New(cfg *config.Config, feedClient *feed.Client, qbitClient *qbit.Client, log *logger.Logger) *Syncer {
	return &Syncer{
		cfg:             cfg,
		feedClient:      feedClient,
		qbitClient:      qbitClient,
		sizeResolver:    feed.NewSizeResolver(),
		log:             log,
		scheduleResetCh: make(chan struct{}, 1),
	}
}

func copyFeedItems(items []feed.Item) []feed.Item {
	if len(items) == 0 {
		return nil
	}
	out := make([]feed.Item, len(items))
	for i, it := range items {
		if len(it.OtherFeedSources) > 0 {
			others := make([]string, len(it.OtherFeedSources))
			copy(others, it.OtherFeedSources)
			it.OtherFeedSources = others
		}
		out[i] = it
	}
	return out
}

// NotifyConfigChanged wakes the scheduler loop so updated intervals take effect immediately.
func (s *Syncer) NotifyConfigChanged() {
	select {
	case s.scheduleResetCh <- struct{}{}:
	default:
	}
}

// InvalidateFeedCache clears the cached feed items so the next fetch pulls fresh data.
func (s *Syncer) InvalidateFeedCache() {
	s.statusMu.Lock()
	s.cachedFeed = nil
	s.feedUpdated = time.Time{}
	s.statusMu.Unlock()
}

// GetCachedFeedSnapshot returns a copy of the currently cached feed items without performing network I/O.
func (s *Syncer) GetCachedFeedSnapshot() []feed.Item {
	s.statusMu.RLock()
	defer s.statusMu.RUnlock()
	return copyFeedItems(s.cachedFeed)
}

func (s *Syncer) triggerBackgroundFeedRefresh() {
	s.statusMu.Lock()
	if s.feedRefreshing {
		s.statusMu.Unlock()
		return
	}
	s.feedRefreshing = true
	s.statusMu.Unlock()

	go func() {
		defer func() {
			s.statusMu.Lock()
			s.feedRefreshing = false
			s.statusMu.Unlock()
		}()
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
		defer cancel()
		_, _ = s.fetchAndCacheFeeds(ctx, true)
	}()
}

func (s *Syncer) GetCachedFeed(ctx context.Context, forceRefresh bool) ([]feed.Item, error) {
	if !forceRefresh {
		s.statusMu.RLock()
		if len(s.cachedFeed) > 0 {
			feedCopy := copyFeedItems(s.cachedFeed)
			stale := time.Since(s.feedUpdated) >= 15*time.Minute
			s.statusMu.RUnlock()
			if stale {
				s.triggerBackgroundFeedRefresh()
			}
			return feedCopy, nil
		}
		s.statusMu.RUnlock()
	}

	return s.fetchAndCacheFeeds(ctx, forceRefresh)
}

func (s *Syncer) fetchAndCacheFeeds(ctx context.Context, forceRefresh bool) ([]feed.Item, error) {
	s.feedFetchMu.Lock()
	defer s.feedFetchMu.Unlock()

	if !forceRefresh {
		s.statusMu.RLock()
		if len(s.cachedFeed) > 0 && time.Since(s.feedUpdated) < 15*time.Minute {
			feedCopy := copyFeedItems(s.cachedFeed)
			s.statusMu.RUnlock()
			return feedCopy, nil
		}
		s.statusMu.RUnlock()
	}

	c := s.cfg.Get()
	feedURLs := c.FeedURLs
	if len(feedURLs) == 0 && c.FeedURL != "" {
		feedURLs = []string{c.FeedURL}
	}

	type feedResult struct {
		items []feed.Item
		err   error
	}
	results := make([]feedResult, len(feedURLs))

	var wg sync.WaitGroup
	for i, u := range feedURLs {
		wg.Add(1)
		go func(idx int, feedURL string) {
			defer wg.Done()
			items, err := s.feedClient.Fetch(ctx, feedURL)
			results[idx] = feedResult{items: items, err: err}
		}(i, u)
	}
	wg.Wait()

	var allItems []feed.Item
	itemIndexMap := make(map[string]int)
	var fetchErrors []string

	for priorityIdx, u := range feedURLs {
		res := results[priorityIdx]
		if res.err != nil {
			s.log.Warn("Failed to fetch RSS feed (%s): %v", u, res.err)
			fetchErrors = append(fetchErrors, fmt.Sprintf("%s: %v", u, res.err))
			continue
		}
		feedName := feed.FeedDisplayName(u)
		feedPriority := priorityIdx + 1
		for _, item := range res.items {
			item.SourceFeedURL = u
			item.SourceFeedName = feedName
			item.FeedPriority = feedPriority

			if item.Size > 0 {
				s.sizeResolver.SetCached(item.TorrentURL, item.Size)
			} else if cachedSize, found := s.sizeResolver.GetCached(item.TorrentURL); found && cachedSize > 0 {
				item.Size = cachedSize
			}

			key := item.GUID
			if key == "" {
				key = item.TorrentURL
			}
			if key == "" {
				key = item.Title
			}

			if existingIdx, found := itemIndexMap[key]; found {
				// The torrent is present across multiple feeds!
				allItems[existingIdx].HasFeedDuplicate = true
				allItems[existingIdx].OtherFeedSources = append(allItems[existingIdx].OtherFeedSources, feedName)
				if allItems[existingIdx].Size == 0 && item.Size > 0 {
					allItems[existingIdx].Size = item.Size
				}
			} else {
				itemIndexMap[key] = len(allItems)
				allItems = append(allItems, item)
			}
		}
	}

	if len(allItems) == 0 && len(fetchErrors) > 0 && len(fetchErrors) == len(feedURLs) {
		return nil, fmt.Errorf("failed to fetch all feeds: %s", strings.Join(fetchErrors, "; "))
	}

	s.statusMu.Lock()
	s.cachedFeed = allItems
	s.feedUpdated = time.Now()
	s.statusMu.Unlock()

	// Queue background resolution for missing sizes
	var pendingURLs []string
	for _, item := range allItems {
		if item.Size == 0 && (strings.HasPrefix(item.TorrentURL, "http://") || strings.HasPrefix(item.TorrentURL, "https://")) {
			pendingURLs = append(pendingURLs, item.TorrentURL)
		}
	}
	if len(pendingURLs) > 0 {
		go s.resolveSizesInBackground(pendingURLs)
	}

	return copyFeedItems(allItems), nil
}

func (s *Syncer) resolveSizesInBackground(urls []string) {
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()
	s.sizeResolver.ResolveAsync(ctx, urls, func(torrentURL string, size int64) {
		if size <= 0 {
			return
		}
		s.statusMu.Lock()
		for i := range s.cachedFeed {
			if s.cachedFeed[i].TorrentURL == torrentURL {
				s.cachedFeed[i].Size = size
			}
		}
		s.statusMu.Unlock()
	})
}

func (s *Syncer) buildFeedInfos(items []feed.Item) []FeedInfo {
	c := s.cfg.Get()
	feedURLs := c.FeedURLs
	if len(feedURLs) == 0 && c.FeedURL != "" {
		feedURLs = []string{c.FeedURL}
	}

	counts := make(map[string]int)
	for _, it := range items {
		counts[it.SourceFeedURL]++
	}

	infos := make([]FeedInfo, len(feedURLs))
	for i, u := range feedURLs {
		infos[i] = FeedInfo{
			URL:      u,
			Name:     feed.FeedDisplayName(u),
			Priority: i + 1,
			Count:    counts[u],
		}
	}
	return infos
}

// GetFeedInfosCached computes feed counts from the in-memory cache without performing network I/O.
func (s *Syncer) GetFeedInfosCached() []FeedInfo {
	return s.buildFeedInfos(s.GetCachedFeedSnapshot())
}

func (s *Syncer) GetFeedInfos(ctx context.Context) []FeedInfo {
	items, _ := s.GetCachedFeed(ctx, false)
	return s.buildFeedInfos(items)
}

func (s *Syncer) CheckQbitHealth(ctx context.Context) (bool, string) {
	c := s.cfg.Get()
	s.qbitClient.UpdateCredentials(c.QbitHost, c.QbitUser, c.QbitPass)

	ver, err := s.qbitClient.CheckHealth(ctx)
	s.statusMu.Lock()
	defer s.statusMu.Unlock()

	if err != nil {
		s.qbitOnline = false
		s.qbitVersion = ""
		return false, err.Error()
	}

	s.qbitOnline = true
	s.qbitVersion = ver
	return true, ver
}

func (s *Syncer) RunSync(ctx context.Context) error {
	s.statusMu.Lock()
	if s.isSyncing {
		s.statusMu.Unlock()
		return fmt.Errorf("sync is already running")
	}
	s.isSyncing = true
	s.statusMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	defer func() {
		s.statusMu.Lock()
		s.isSyncing = false
		s.lastSync = time.Now()
		s.statusMu.Unlock()
	}()

	s.log.Info("Starting sync cycle...")

	c := s.cfg.Get()
	s.qbitClient.UpdateCredentials(c.QbitHost, c.QbitUser, c.QbitPass)

	// 1. Check qBittorrent Connection
	if err := s.qbitClient.Login(ctx); err != nil {
		errMsg := fmt.Sprintf("qBittorrent connection failed at %s: %v", c.QbitHost, err)
		s.log.Error("%s", errMsg)
		s.statusMu.Lock()
		s.lastError = errMsg
		s.qbitOnline = false
		s.statusMu.Unlock()
		return err
	}

	ver, _ := s.qbitClient.CheckHealth(ctx)
	s.statusMu.Lock()
	s.qbitOnline = true
	s.qbitVersion = ver
	s.lastError = ""
	s.statusMu.Unlock()

	s.log.Success("Connected to qBittorrent (v%s) at %s", ver, c.QbitHost)

	// 2. Fetch RSS feed(s)
	feedURLs := c.FeedURLs
	if len(feedURLs) == 0 && c.FeedURL != "" {
		feedURLs = []string{c.FeedURL}
	}
	s.log.Info("Fetching RSS feeds (%d source(s)): %s", len(feedURLs), strings.Join(feedURLs, ", "))
	feedItems, err := s.GetCachedFeed(ctx, true)
	if err != nil {
		errMsg := fmt.Sprintf("Failed to fetch feeds: %v", err)
		s.log.Error("%s", errMsg)
		s.statusMu.Lock()
		s.lastError = errMsg
		s.statusMu.Unlock()
		return err
	}
	s.log.Info("Fetched %d total items across %d feed(s)", len(feedItems), len(feedURLs))

	// 3. Fetch active torrents from qBittorrent
	activeTorrents, err := s.qbitClient.GetTorrents(ctx, c.QbitCategory)
	if err != nil {
		errMsg := fmt.Sprintf("Failed to get torrents from qBittorrent: %v", err)
		s.log.Error("%s", errMsg)
		s.statusMu.Lock()
		s.lastError = errMsg
		s.statusMu.Unlock()
		return err
	}

	// Cross-populate sizes from active qBittorrent torrents into cached feed
	s.statusMu.Lock()
	for i := range s.cachedFeed {
		if s.cachedFeed[i].Size > 0 {
			continue
		}
		expName := s.cachedFeed[i].ExpectedName
		if expName == "" {
			expName = feed.ExtractFilenameFromURL(s.cachedFeed[i].TorrentURL)
		}
		for _, t := range activeTorrents {
			if t.Size > 0 && feed.IsTorrentMatching(t.Name, expName) {
				s.cachedFeed[i].Size = t.Size
				s.sizeResolver.SetCached(s.cachedFeed[i].TorrentURL, t.Size)
				break
			}
		}
	}
	s.statusMu.Unlock()

	// 4. Process each enabled target rule
	for key, rule := range c.Rules {
		if !rule.Enabled {
			continue
		}

		pattern, err := regexp.Compile("(?i)" + rule.TitleRegex)
		if err != nil {
			s.log.Error("[%s] Invalid regex '%s': %v", key, rule.TitleRegex, err)
			continue
		}

		var matchingItems []feed.Item
		for _, item := range feedItems {
			// If rule is tied to a specific feed, only match against that feed
			if rule.FeedURL != "" && item.SourceFeedURL != "" && item.SourceFeedURL != rule.FeedURL {
				continue
			}
			if pattern.MatchString(item.Title) && item.TorrentURL != "" {
				matchingItems = append(matchingItems, item)
			}
		}

		if len(matchingItems) == 0 {
			s.log.Warn("[%s] No matching entries in feed for regex: %s", key, rule.TitleRegex)
			continue
		}

		latestItem := matchingItems[0]
		expectedName := latestItem.ExpectedName
		if expectedName == "" {
			expectedName = feed.ExtractFilenameFromURL(latestItem.TorrentURL)
		}

		// Find torrents in qBittorrent belonging to this family
		var familyTorrents []qbit.Torrent
		for _, t := range activeTorrents {
			if feed.IsSameFamily(t.Name, expectedName) {
				familyTorrents = append(familyTorrents, t)
			}
		}

		alreadyPresent := false
		for _, t := range familyTorrents {
			if feed.IsTorrentMatching(t.Name, expectedName) {
				alreadyPresent = true
				break
			}
		}

		savePath := c.SavePath
		if rule.SavePath != "" {
			savePath = rule.SavePath
		}

		newTorrentAdded := false
		if alreadyPresent {
			s.log.Info("[%s] Up to date: %s", key, latestItem.Title)
		} else {
			s.log.Success("[%s] Adding new release: %s", key, latestItem.Title)
			err := s.qbitClient.AddTorrent(ctx, latestItem.TorrentURL, c.QbitCategory, savePath, nil, c.SequentialDownload)
			if err != nil {
				s.log.Error("[%s] Failed to add torrent: %v", key, err)
			} else {
				s.log.Success("[%s] Successfully queued in qBittorrent", key)
				newTorrentAdded = true
			}
		}

		if rule.AutoPurge {
			// Safety guarantee: only purge obsolete versions if the new release is already present
			// OR was successfully added to qBittorrent. If adding the new torrent failed, never purge!
			if !alreadyPresent && !newTorrentAdded {
				s.log.Warn("[%s] Skipping auto-purge because new release failed to queue in qBittorrent", key)
			} else {
				for _, oldT := range familyTorrents {
					if !feed.IsTorrentMatching(oldT.Name, expectedName) {
						shortHash := oldT.Hash
						if len(shortHash) > 8 {
							shortHash = shortHash[:8]
						}
						s.log.Warn("[%s] Purging obsolete version: %s (hash: %s)", key, oldT.Name, shortHash)
						if err := s.qbitClient.DeleteTorrent(ctx, oldT.Hash, true); err != nil {
							s.log.Error("[%s] Error purging torrent %s: %v", key, oldT.Name, err)
						} else {
							s.log.Success("[%s] Purged obsolete version: %s", key, oldT.Name)
						}
					}
				}
			}
		}
	}

	s.log.Success("Sync cycle completed successfully.")
	return nil
}

func (s *Syncer) Start(ctx context.Context) {
	// Initial health check & sync
	go func() {
		time.Sleep(1 * time.Second)
		_ = s.RunSync(ctx)
	}()

	// Scheduled interval loop
	go func() {
		for {
			c := s.cfg.Get()
			interval := c.CheckIntervalSeconds
			if interval <= 0 {
				interval = 43200
			}

			timer := time.NewTimer(time.Duration(interval) * time.Second)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-s.scheduleResetCh:
				timer.Stop()
			case <-timer.C:
				_ = s.RunSync(ctx)
			}
		}
	}()

	// Immediate mode background watcher: polls feed periodically (every 15m)
	// and triggers immediate purge & download if updates are detected for tracked rules
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-time.After(15 * time.Minute):
				c := s.cfg.Get()
				if c.SyncMode != "scheduled" {
					_ = s.RunSync(ctx)
				}
			}
		}
	}()
}

// SyncIfImmediate executes a sync in the background if the configuration is set to immediate mode.
func (s *Syncer) SyncIfImmediate(ctx context.Context) {
	c := s.cfg.Get()
	if c.SyncMode != "scheduled" {
		go func() {
			syncCtx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
			defer cancel()
			_ = s.RunSync(syncCtx)
		}()
	}
}

func (s *Syncer) Status() Status {
	s.statusMu.RLock()
	defer s.statusMu.RUnlock()

	c := s.cfg.Get()
	activeCount := 0
	for _, r := range c.Rules {
		if r.Enabled {
			activeCount++
		}
	}

	interval := c.CheckIntervalSeconds
	if interval <= 0 {
		interval = 43200
	}

	var nextSync time.Time
	if !s.lastSync.IsZero() {
		nextSync = s.lastSync.Add(time.Duration(interval) * time.Second)
	}

	qbitStatus := "Offline"
	if s.qbitOnline {
		qbitStatus = "Connected"
	}

	return Status{
		LastSyncTime:     s.lastSync,
		NextSyncTime:     nextSync,
		IsSyncing:        s.isSyncing,
		LastError:        s.lastError,
		ActiveRulesCount: activeCount,
		TotalRulesCount:  len(c.Rules),
		CachedFeedCount:  len(s.cachedFeed),
		QbitStatus:       qbitStatus,
		QbitVersion:      s.qbitVersion,
	}
}
