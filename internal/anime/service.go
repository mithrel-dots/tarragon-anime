package anime

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log"
	"maps"
	"math"
	"net/url"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/aniskip"
	"tarragon-anime/internal/mpv"
	"tarragon-anime/internal/provider"
	"tarragon-anime/internal/store"
	"tarragon-anime/internal/streamlog"
)

type aniListClient interface {
	Search(context.Context, string) ([]anilist.Media, error)
	Get(context.Context, int) (anilist.Media, error)
}

type providerClient = provider.Client

type streamInvalidator interface {
	InvalidateStreams(provider.Episode, string, string)
}

type player interface {
	Play(context.Context, mpv.Stream, string, float64) (mpv.SessionController, error)
}

type stateStore interface {
	ProviderMapping(context.Context, int, string) (string, bool, error)
	SaveProviderMapping(context.Context, int, string, string) error
	CachedMedia(context.Context, int) (store.MediaInfo, bool, error)
	SearchMedia(context.Context, string) ([]store.MediaInfo, error)
	Progress(context.Context, int, int) (store.Progress, bool, error)
	SaveProgress(context.Context, store.Progress) error
	SaveMedia(context.Context, store.MediaInfo) error
	SaveMediaSummary(context.Context, store.MediaInfo) (int, error)
	MediaProgress(context.Context, int) (store.Progress, bool, error)
	ResumeEntries(context.Context, int) ([]store.ResumeEntry, error)
	EnqueueSync(context.Context, string, int, int) error
	LockSync(context.Context) (func(), error)
	PendingSyncs(context.Context, string, int, int, bool) ([]store.SyncItem, error)
	CompleteSync(context.Context, int, store.SyncItem) error
	RecordSyncFailure(context.Context, int64, string) error
}

type syncClient interface {
	Pin() (anilist.Authenticated, string, error)
}

const previewBudget = time.Second

type previewCache interface {
	Get(context.Context, int, string) (string, error)
}

type skipClient interface {
	SkipTimes(context.Context, int, int, float64) ([]aniskip.SkipTime, error)
}

// tokenStore exposes AniList sign-in state so sync activates as soon as a
// token is saved, without restarting the plugin.
type tokenStore interface {
	Token() (string, error)
	Delete() error
	AuthorizationURL(string) (string, error)
}

// browser opens the AniList consent page in the user's default browser.
type browser interface {
	Open(string) error
}

type Service struct {
	anilist   aniListClient
	providers map[string]providerClient
	player    player
	state     stateStore
	preview   previewCache
	sync      syncClient
	tokens    tokenStore
	browser   browser
	config    Config
	logger    *log.Logger
	skips     skipClient

	cacheMu  sync.RWMutex
	media    map[int]anilist.Media
	episodes map[int][]Episode

	playbackMu sync.Mutex
	active     *activePlayback

	accountMu         sync.Mutex
	accountCredential string
	accountName       string

	changeMu       sync.Mutex
	changeWatchers map[chan struct{}]struct{}
	stopAuthWatch  func()

	rootCtx       context.Context
	rootCancel    context.CancelFunc
	lifecycleMu   sync.Mutex
	closed        bool
	workers       sync.WaitGroup
	serviceClose  sync.Once
	providerSlots chan struct{}
}

type activePlayback struct {
	ctx      context.Context
	cancel   context.CancelFunc
	session  mpv.SessionController
	episodes []Episode
	index    int
	entryID  int64
	pending  []pendingEpisode
	loaded   bool
	malID    int
	// provider pins every episode of this playback to one provider; empty
	// races the configured providers.
	provider string

	startPosition  float64
	position       float64
	positionKnown  bool
	duration       float64
	hasProgress    bool
	lastSaved      time.Time
	complete       bool
	synced         bool
	skipTimes      []aniskip.SkipTime
	skipLoaded     bool
	skipped        map[int]bool
	nextResults    chan nextResult
	nextPrefetch   *nextPrefetch
	nextReady      *nextResult
	nextGeneration uint64
	nextTriggered  bool
	ended          bool
	closeOnce      sync.Once
}

type pendingEpisode struct {
	entryID int64
	index   int
	episode Episode
	start   float64
	malID   int
}

type nextPrefetch struct {
	generation uint64
	cancel     context.CancelFunc
}

type nextResult struct {
	generation uint64
	episode    Episode
	stream     mpv.Stream
	err        error
}

func NewService(anilistClient aniListClient, provider providerClient, player player, state stateStore, previews previewCache, syncer syncClient, config Config, logger *log.Logger) *Service {
	return NewServiceWithProviders(anilistClient, map[string]providerClient{"allanime": provider}, player, state, previews, syncer, config, logger)
}

func NewServiceWithProviders(anilistClient aniListClient, providers map[string]providerClient, player player, state stateStore, previews previewCache, syncer syncClient, config Config, logger *log.Logger) *Service {
	if logger == nil {
		logger = log.New(io.Discard, "", 0)
	}
	rootCtx, rootCancel := context.WithCancel(context.Background())
	return &Service{
		anilist: anilistClient, providers: cloneProviders(providers), player: player, state: state, preview: previews,
		sync: syncer, config: config, logger: logger, media: make(map[int]anilist.Media),
		episodes: make(map[int][]Episode), rootCtx: rootCtx, rootCancel: rootCancel,
		providerSlots: make(chan struct{}, 4),
	}
}

func cloneProviders(values map[string]providerClient) map[string]providerClient {
	result := make(map[string]providerClient, len(values))
	for name, client := range values {
		result[strings.ToLower(strings.TrimSpace(name))] = client
	}
	return result
}

// WithAuth configures sign-in before the service starts handling requests.
func (s *Service) WithAuth(tokens tokenStore, opener browser) *Service {
	if s.stopAuthWatch != nil {
		s.stopAuthWatch()
		s.stopAuthWatch = nil
	}
	s.tokens = tokens
	s.browser = opener
	if watcher, ok := tokens.(interface {
		WatchTokenChanges(func()) (func(), error)
	}); ok {
		stop, err := watcher.WatchTokenChanges(s.notifyChange)
		if err != nil {
			s.logger.Print("could not watch AniList sign-in changes")
		} else {
			s.stopAuthWatch = stop
		}
	}
	return s
}

// WithSkip enables optional AniSkip metadata without making playback depend on
// the external service being available.
func (s *Service) WithSkip(client skipClient) *Service {
	s.skips = client
	return s
}

// SignedIn reports whether an AniList token is currently stored.
func (s *Service) SignedIn() bool {
	if s.tokens == nil {
		return false
	}
	token, err := s.tokens.Token()
	if err != nil {
		s.logger.Printf("read AniList token: %v", err)
		return false
	}
	return token != ""
}

// StartLogin opens the AniList consent page for the implicit grant.
func (s *Service) StartLogin(context.Context) error {
	if s.browser == nil || s.tokens == nil {
		return fmt.Errorf("AniList sign-in is unavailable")
	}
	url, err := s.tokens.AuthorizationURL(s.config.ClientID)
	if err != nil {
		return err
	}
	if err := s.browser.Open(url); err != nil {
		return fmt.Errorf("open AniList sign-in: %w", err)
	}
	s.logger.Printf("AniList sign-in started")
	return nil
}

// Account returns the signed-in AniList username, caching it per token so the
// launcher does not query AniList on every keystroke.
func (s *Service) Account(ctx context.Context) string {
	if s.sync == nil {
		return ""
	}
	client, credential, err := s.sync.Pin()
	if err != nil {
		return ""
	}
	s.accountMu.Lock()
	defer s.accountMu.Unlock()
	if s.accountCredential == credential {
		return s.accountName
	}
	viewer, err := client.Viewer(ctx)
	if err != nil {
		s.logger.Printf("look up AniList account: %v", err)
		return ""
	}
	s.accountCredential, s.accountName = credential, viewer.Name
	return s.accountName
}

// Logout cancels pending AniList sign-in and removes the stored token.
func (s *Service) Logout(context.Context) error {
	if s.tokens == nil {
		return fmt.Errorf("AniList sign-in is unavailable")
	}
	if err := s.tokens.Delete(); err != nil {
		return err
	}
	s.accountMu.Lock()
	s.accountCredential, s.accountName = "", ""
	s.accountMu.Unlock()
	if s.stopAuthWatch == nil {
		s.notifyChange()
	}
	s.logger.Printf("AniList signed out")
	return nil
}

func (s *Service) List(ctx context.Context, status string) ([]ListItem, error) {
	if s.sync == nil {
		return nil, fmt.Errorf("AniList list access is unavailable")
	}
	client, _, err := s.sync.Pin()
	if err != nil {
		return nil, err
	}
	viewer, err := client.Viewer(ctx)
	if err != nil {
		return nil, fmt.Errorf("get AniList viewer for list: %w", err)
	}
	items, err := client.List(ctx, viewer.ID, status)
	if err != nil {
		return nil, err
	}
	previewCtx, cancel := context.WithTimeout(ctx, previewBudget)
	defer cancel()
	result := make([]ListItem, 0, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		media := s.cacheMedia(ctx, previewCtx, item.Media)
		result = append(result, ListItem{Media: media, Status: item.Status, Progress: item.Progress})
	}
	return result, ctx.Err()
}

func (s *Service) SetListStatus(ctx context.Context, mediaID int, status string) error {
	if s.sync == nil {
		return fmt.Errorf("AniList list access is unavailable")
	}
	client, _, err := s.sync.Pin()
	if err != nil {
		return err
	}
	return client.SetStatus(ctx, mediaID, status)
}

func (s *Service) OpenMedia(_ context.Context, mediaID int) error {
	if s.browser == nil {
		return fmt.Errorf("AniList page opening is unavailable")
	}
	if err := s.browser.Open(fmt.Sprintf("https://anilist.co/anime/%d", mediaID)); err != nil {
		return fmt.Errorf("open AniList page: %w", err)
	}
	return nil
}

func (s *Service) Search(ctx context.Context, query string) ([]Media, error) {
	if strings.TrimSpace(query) == "" {
		return nil, nil
	}
	var items []anilist.Media
	var err error
	if s.anilist == nil {
		err = fmt.Errorf("AniList client is unavailable")
	} else {
		items, err = s.anilist.Search(ctx, query)
	}
	if err != nil {
		cached, cacheErr := s.cachedSearch(ctx, query)
		if cacheErr == nil && len(cached) > 0 {
			s.logger.Printf("AniList search unavailable, using cached media query=%q", query)
			return cached, nil
		}
		return nil, err
	}
	previewCtx, cancel := context.WithTimeout(ctx, previewBudget)
	defer cancel()
	result := make([]Media, 0, len(items))
	for _, item := range items {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		result = append(result, s.cacheMedia(ctx, previewCtx, item))
	}
	return result, ctx.Err()
}

func (s *Service) cachedSearch(ctx context.Context, query string) ([]Media, error) {
	if s.state == nil {
		return nil, nil
	}
	items, err := s.state.SearchMedia(ctx, query)
	if err != nil {
		return nil, err
	}
	result := make([]Media, 0, len(items))
	for _, item := range items {
		result = append(result, mediaFromAniList(mediaFromStore(item)))
	}
	return result, nil
}

func (s *Service) cacheMedia(ctx, previewCtx context.Context, item anilist.Media) Media {
	media := mediaFromAniList(item)
	if s.preview != nil {
		path, err := s.preview.Get(previewCtx, item.ID, item.CoverURL)
		if err == nil {
			media.CoverURL = path
		} else if previewCtx.Err() == nil {
			s.logger.Printf("cache preview media_id=%d: %v", item.ID, err)
		}
	}
	if ctx.Err() != nil {
		return media
	}
	s.cacheMu.Lock()
	defer s.cacheMu.Unlock()
	if s.state != nil {
		airedEpisodes, err := s.state.SaveMediaSummary(ctx, store.MediaInfo{
			ID: media.ID, Title: media.Title, PreviewPath: media.CoverURL, Episodes: media.Episodes,
			AiredEpisodes: item.AiredEpisodes,
		})
		if err != nil {
			s.logger.Printf("save media media_id=%d: %v", media.ID, err)
		} else {
			item.AiredEpisodes = airedEpisodes
		}
	}
	if cached, ok := s.media[item.ID]; ok && item.AiredEpisodes < 0 {
		item.AiredEpisodes = cached.AiredEpisodes
	}
	s.media[item.ID] = item
	return media
}

// ContinueWatching lists recently played anime so the launcher can resume without a search.
func (s *Service) ContinueWatching(ctx context.Context, limit int) ([]Resume, error) {
	if s.state == nil {
		return nil, nil
	}
	entries, err := s.state.ResumeEntries(ctx, limit)
	if err != nil {
		return nil, err
	}
	result := make([]Resume, 0, len(entries))
	for _, entry := range entries {
		episode := entry.Episode
		if entry.Complete && (entry.TotalEpisodes == 0 || episode < entry.TotalEpisodes) {
			episode++
		}
		result = append(result, Resume{
			MediaID: entry.MediaID, Title: entry.Title, PreviewPath: entry.PreviewPath,
			Episode: episode, Position: entry.Position, TotalEpisodes: entry.TotalEpisodes,
			Continues: !entry.Complete && entry.Position > 0,
		})
	}
	return result, nil
}

// ResumeMedia continues an anime from the last watched episode. A non-empty
// provider replaces the configured providers for the whole playback.
func (s *Service) ResumeMedia(ctx context.Context, mediaID int, provider string) error {
	streamlog.ReportActionProgress(ctx, "Finding episode…")
	episodes, err := s.Episodes(ctx, mediaID)
	if err != nil {
		return err
	}
	index := 0
	if s.state != nil {
		progress, found, err := s.state.MediaProgress(ctx, mediaID)
		if err != nil {
			s.logger.Printf("load media progress media_id=%d: %v", mediaID, err)
		} else if found {
			index = episodeIndex(episodes, progress.Episode)
			if index < 0 {
				return fmt.Errorf("saved episode %d is not listed for AniList %d; use play %d %d to request it explicitly",
					progress.Episode, mediaID, mediaID, progress.Episode)
			}
			if progress.Complete {
				if next := episodeIndex(episodes, progress.Episode+1); next >= 0 {
					index = next
				}
			}
		}
	}
	if len(episodes) == 0 {
		return fmt.Errorf("no episodes are available for AniList %d", mediaID)
	}
	return s.playEpisode(ctx, episodes, index, nil, provider)
}

// Providers lists every provider playback can be pinned to, configured or not.
func (s *Service) Providers() []string {
	return slices.Sorted(maps.Keys(s.providers))
}

func (s *Service) Episodes(ctx context.Context, mediaID int) ([]Episode, error) {
	episodes, media, err := s.refreshEpisodes(ctx, mediaID)
	if err == nil && media.AiredEpisodes < 0 {
		return nil, fmt.Errorf("AniList has no aired episode count for %s; try again when its metadata is available", media.Title)
	}
	return episodes, err
}

func (s *Service) refreshEpisodes(ctx context.Context, mediaID int) ([]Episode, anilist.Media, error) {
	// Refresh airing metadata on each listing so a long-running plugin sees new releases.
	var media anilist.Media
	var err error
	if s.anilist != nil {
		media, err = s.anilist.Get(ctx, mediaID)
	} else {
		err = fmt.Errorf("AniList client is unavailable")
	}
	if ctx.Err() != nil {
		return nil, anilist.Media{}, ctx.Err()
	}
	if err != nil {
		s.cacheMu.RLock()
		cached, found := s.media[mediaID]
		s.cacheMu.RUnlock()
		if !found {
			cached, found, _ = s.cachedMedia(ctx, mediaID)
		}
		if !found {
			return nil, anilist.Media{}, err
		}
		s.logger.Printf("AniList episodes unavailable, using cached media media_id=%d: %v", mediaID, err)
		media = cached
	}
	s.cacheMu.Lock()
	if err != nil {
		if cached, found := s.media[mediaID]; found {
			media = cached
		}
	} else if s.state != nil {
		// Keep an existing local preview; listing episodes must not download artwork.
		cached, _, _ := s.state.CachedMedia(ctx, mediaID)
		cached.ID, cached.Title = mediaID, media.Title
		cached.Episodes, cached.AiredEpisodes = media.Episodes, media.AiredEpisodes
		if err := s.state.SaveMedia(ctx, cached); err != nil {
			s.logger.Printf("save episode metadata media_id=%d: %v", mediaID, err)
		}
	}
	s.media[mediaID] = media
	delete(s.episodes, mediaID)
	s.cacheMu.Unlock()
	if media.AiredEpisodes < 0 {
		return nil, media, nil
	}
	result := make([]Episode, 0, media.AiredEpisodes)
	for number := 1; number <= media.AiredEpisodes; number++ {
		result = append(result, Episode{
			MediaID: mediaID, Number: number,
			Title: fmt.Sprintf("%s - Episode %d", media.Title, number),
		})
	}
	s.cacheMu.Lock()
	s.episodes[mediaID] = append([]Episode(nil), result...)
	s.cacheMu.Unlock()
	s.logger.Printf("AniList episodes media_id=%d count=%d", mediaID, len(result))
	return result, media, nil
}

func (s *Service) Play(ctx context.Context, mediaID, episodeNumber int, provider string) error {
	episode := Episode{MediaID: mediaID, Number: episodeNumber}
	if mediaID <= 0 || episodeNumber <= 0 {
		return fmt.Errorf("invalid episode %s", episode.ResultID())
	}
	streamlog.ReportActionProgress(ctx, "Finding episode…")
	episodes, media, err := s.refreshEpisodes(ctx, mediaID)
	if err != nil {
		return err
	}
	if index := episodeIndex(episodes, episodeNumber); index >= 0 {
		return s.playEpisode(ctx, episodes, index, nil, provider)
	}
	if media.ID != mediaID || media.IDMal <= 0 {
		return fmt.Errorf("episode %d is not available for AniList %d", episodeNumber, mediaID)
	}
	// An exact-ID match can play once without adding an unlisted episode to navigation.
	return s.playEpisode(ctx, []Episode{episode}, 0, &media, provider)
}

func (s *Service) PlayEpisode(ctx context.Context, episode Episode) error {
	if episode.MediaID <= 0 || episode.Number <= 0 {
		return fmt.Errorf("invalid episode %s", episode.ResultID())
	}
	streamlog.ReportActionProgress(ctx, "Finding episode…")
	episodes, err := s.availableEpisodes(ctx, episode.MediaID)
	if err != nil {
		return err
	}
	index := episodeIndex(episodes, episode.Number)
	if index < 0 {
		return fmt.Errorf("episode %d is not available for AniList %d", episode.Number, episode.MediaID)
	}
	return s.playEpisode(ctx, episodes, index, nil, "")
}

func (s *Service) playEpisode(ctx context.Context, episodes []Episode, index int, exactMAL *anilist.Media, provider string) error {
	streamlog.ReportActionProgress(ctx, "Resolving stream…")
	stream, episode, err := s.resolveEpisodeStream(ctx, episodes[index], exactMAL, provider)
	if err != nil {
		return err
	}
	malID := s.mediaMALID(ctx, episode)
	start := s.resumePosition(ctx, episode)
	streamlog.ReportActionProgress(ctx, "Starting mpv…")
	s.logger.Printf("stream served provider=%s media_id=%d episode=%d", episode.Provider, episode.MediaID, episode.Number)
	session, err := s.player.Play(ctx, stream, episode.Title, start)
	if err != nil {
		s.invalidateStreams(episode)
		return fmt.Errorf("launch mpv: %w", err)
	}
	episodes[index] = episode
	playbackCtx, cancel := context.WithCancel(s.rootCtx)
	active := &activePlayback{
		ctx: playbackCtx, cancel: cancel, session: session,
		episodes: episodes, index: index, entryID: session.InitialEntryID(),
		startPosition: start, position: start, lastSaved: time.Now(),
		skipped:     make(map[int]bool),
		malID:       malID,
		provider:    provider,
		nextResults: make(chan nextResult, 1),
	}

	s.playbackMu.Lock()
	previous := s.active
	s.active = active
	s.playbackMu.Unlock()
	if !s.launch(func() { s.controlPlayback(active) }) {
		active.stop()
		s.playbackMu.Lock()
		if s.active == active {
			s.active = nil
		}
		s.playbackMu.Unlock()
		return fmt.Errorf("service is closed")
	}
	if previous != nil {
		previous.stop()
	}
	return nil
}

func (s *Service) Close() {
	s.serviceClose.Do(func() {
		s.lifecycleMu.Lock()
		s.closed = true
		s.rootCancel()
		s.lifecycleMu.Unlock()

		if s.stopAuthWatch != nil {
			s.stopAuthWatch()
		}
		s.playbackMu.Lock()
		active := s.active
		s.active = nil
		s.playbackMu.Unlock()
		if active != nil {
			active.stop()
		}
		s.workers.Wait()
		s.changeMu.Lock()
		for changes := range s.changeWatchers {
			close(changes)
		}
		clear(s.changeWatchers)
		s.changeMu.Unlock()
	})
}

func (s *Service) launch(run func()) bool {
	s.lifecycleMu.Lock()
	defer s.lifecycleMu.Unlock()
	if s.closed {
		return false
	}
	s.workers.Add(1)
	go func() {
		defer s.workers.Done()
		run()
	}()
	return true
}

func (s *Service) controlPlayback(active *activePlayback) {
	defer func() {
		active.stop()
		if active.entryID != 0 {
			s.saveProgress(active, active.complete)
		}
		s.playbackMu.Lock()
		if s.active == active {
			s.active = nil
		}
		s.playbackMu.Unlock()
	}()
	for {
		select {
		case <-active.ctx.Done():
			return
		case event, ok := <-active.session.Events():
			if !ok {
				return
			}
			s.handlePlaybackEvent(active, event)
		case result := <-active.nextResults:
			s.handleNextResult(active, result)
		}
	}
}

func (s *Service) handlePlaybackEvent(active *activePlayback, event mpv.Event) {
	switch event.Type {
	case mpv.EventStartFile, mpv.EventFileLoaded, mpv.EventEndFile, mpv.EventPosition, mpv.EventDuration, mpv.EventSkip:
		if event.EntryID == 0 || (event.EntryID != active.entryID && !active.activatePending(event.EntryID)) {
			return
		}
	}
	replacing := len(active.pending) > 0
	switch event.Type {
	case mpv.EventPosition, mpv.EventDuration:
		if !active.loaded {
			return
		}
		if event.Type == mpv.EventPosition {
			active.position = event.Value
			active.positionKnown = true
			active.hasProgress = active.hasProgress || (event.Value >= 1 && math.Abs(event.Value-active.startPosition) >= 1)
			if !replacing {
				s.autoSkip(active)
			}
		} else {
			active.duration = event.Value
			if !replacing && event.Value > 0 && !active.skipLoaded {
				active.skipLoaded = true
				active.skipTimes = s.fetchSkipTimes(active.ctx, active.malID, active.episodes[active.index], event.Value)
			}
		}
		if active.positionKnown && active.duration > 0 {
			percent := active.position / active.duration * 100
			if active.hasProgress && percent >= s.config.Sync.ThresholdPercent {
				if !active.complete {
					s.saveProgress(active, true)
				}
				if s.config.Sync.Trigger == "threshold" {
					s.queueSync(active)
				}
			}
			if !replacing && percent >= s.config.AutoNextThresholdPercent {
				s.startNextPrefetch(active)
			}
		}
		if !active.complete && time.Since(active.lastSaved) >= 10*time.Second {
			s.saveProgress(active, false)
		}
	case mpv.EventFileLoaded:
		active.loaded = true
		if s.config.Sync.Trigger == "start" {
			s.queueSync(active)
		}
	case mpv.EventEndFile:
		if event.Reason == "redirect" {
			if event.InsertID > 0 && event.InsertCount == 1 {
				active.entryID = event.InsertID
				return
			}
			// shortcut: leave playlist children untracked until the whole group can be tracked.
			s.logger.Printf("mpv redirect left untracked entry_id=%d children=%d", event.EntryID, event.InsertCount)
		}
		if event.Reason == "error" {
			s.invalidateStreams(active.episodes[active.index])
		}
		eof := event.Reason == "eof" && active.loaded
		s.saveProgress(active, eof || active.complete)
		active.entryID, active.loaded = 0, false
		if eof && s.config.Sync.Trigger == "eof" {
			s.queueSync(active)
		}
		if replacing || !eof {
			s.cancelNextPrefetch(active)
		} else {
			if s.config.AutoNext {
				active.ended = true
				s.startNextPrefetch(active)
				s.loadPreparedNext(active)
			} else {
				active.stop()
			}
		}
	case mpv.EventNext:
		s.navigate(active, 1, true)
	case mpv.EventPrevious:
		s.navigate(active, -1, true)
	case mpv.EventSkip:
		if !replacing {
			s.manualSkip(active)
		}
	case mpv.EventShutdown:
		active.cancel()
	}
}

func (s *Service) startNextPrefetch(active *activePlayback) {
	if !s.config.AutoNext || active.nextTriggered {
		return
	}
	active.nextTriggered = true
	targetIndex := active.index + 1
	if targetIndex >= len(active.episodes) {
		_ = active.session.ShowText(active.ctx, "No next episode available")
		return
	}
	target := active.episodes[targetIndex]
	active.nextGeneration++
	generation := active.nextGeneration
	ctx, cancel := context.WithCancel(active.ctx)
	active.nextPrefetch = &nextPrefetch{generation: generation, cancel: cancel}
	if !s.launch(func() {
		stream, resolved, err := s.resolveEpisodeStream(ctx, target, nil, active.provider)
		select {
		case active.nextResults <- nextResult{generation: generation, episode: resolved, stream: stream, err: err}:
		case <-ctx.Done():
		}
	}) {
		cancel()
		active.nextPrefetch = nil
	}
}

func (s *Service) handleNextResult(active *activePlayback, result nextResult) {
	prefetch := active.nextPrefetch
	if prefetch == nil || result.generation != prefetch.generation {
		return
	}
	active.nextPrefetch = nil
	prefetch.cancel()
	if result.err != nil {
		s.logger.Printf("prefetch next episode %d: %v", result.episode.Number, result.err)
		_ = active.session.ShowText(active.ctx, "Could not prepare next episode")
		return
	}
	active.nextReady = &result
	if active.ended {
		s.loadPreparedNext(active)
	}
}

func (s *Service) loadPreparedNext(active *activePlayback) {
	if active.nextReady == nil {
		return
	}
	result := active.nextReady
	active.nextReady = nil
	start := s.resumePosition(active.ctx, result.episode)
	malID := s.mediaMALID(active.ctx, result.episode)
	if err := s.loadEpisode(active, result.episode, result.stream, start, malID); err != nil {
		s.logger.Printf("load next episode %d: %v", result.episode.Number, err)
		_ = active.session.ShowText(active.ctx, "Could not load next episode")
	}
}

func (s *Service) cancelNextPrefetch(active *activePlayback) {
	if active.nextPrefetch != nil {
		active.nextPrefetch.cancel()
		active.nextPrefetch = nil
	}
	active.nextReady = nil
	active.nextGeneration++
}

// Run exchanges AniList progress until the plugin shuts down, so remote history
// is imported and progress recorded while offline is not lost.
func (s *Service) Run(ctx context.Context) {
	if !s.syncConfigured() {
		return
	}
	runCtx, cancel := context.WithCancel(ctx)
	stopRootCancel := context.AfterFunc(s.rootCtx, cancel)
	defer func() {
		stopRootCancel()
		cancel()
	}()
	s.PullSync(runCtx)
	s.FlushSync(runCtx)
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-runCtx.Done():
			return
		case <-ticker.C:
			s.PullSync(runCtx)
			s.FlushSync(runCtx)
		}
	}
}

func (s *Service) syncConfigured() bool {
	return s.config.Sync.Enabled && s.sync != nil && s.state != nil
}

// PullSync imports the signed-in user's AniList progress into local history.
func (s *Service) PullSync(ctx context.Context) {
	if !s.syncConfigured() {
		return
	}
	unlock, err := s.state.LockSync(ctx)
	if err != nil {
		s.logSyncLockError(ctx, err)
		return
	}
	defer unlock()

	client, _, err := s.sync.Pin()
	if err != nil {
		s.logSyncCredentialError(err)
		return
	}
	viewer, err := client.Viewer(ctx)
	if err != nil {
		s.logger.Printf("get AniList viewer for history sync: %v", err)
		return
	}
	items, err := client.List(ctx, viewer.ID, "")
	if err != nil {
		s.logger.Printf("read AniList history: %v", err)
		return
	}
	previewCtx, cancel := context.WithTimeout(ctx, previewBudget)
	defer cancel()
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		if item.Progress <= 0 {
			continue
		}
		local, found, err := s.state.MediaProgress(ctx, item.Media.ID)
		if err != nil {
			s.logger.Printf("read local history media_id=%d: %v", item.Media.ID, err)
			continue
		}
		if found {
			switch s.config.Sync.Conflict {
			case "local":
				continue
			case "highest":
				if local.Episode >= item.Progress {
					continue
				}
			case "remote":
				if local.Episode == item.Progress && local.Complete {
					continue
				}
			}
		}
		s.cacheMedia(ctx, previewCtx, item.Media)
		if err := s.state.SaveProgress(ctx, store.Progress{
			MediaID: item.Media.ID, Episode: item.Progress, Complete: true,
		}); err != nil {
			s.logger.Printf("import AniList history media_id=%d episode=%d: %v", item.Media.ID, item.Progress, err)
			continue
		}
		s.notifyChange()
		s.logger.Printf("AniList history imported media_id=%d episode=%d", item.Media.ID, item.Progress)
	}
}

func (s *Service) queueSync(active *activePlayback) {
	if !s.syncConfigured() || active.synced || active.index < 0 || active.index >= len(active.episodes) {
		return
	}
	_, credential, err := s.sync.Pin()
	if err != nil {
		s.logSyncCredentialError(err)
		return
	}
	episode := active.episodes[active.index]
	ctx, cancel := context.WithTimeout(context.WithoutCancel(active.ctx), 5*time.Second)
	defer cancel()
	if err := s.state.EnqueueSync(ctx, credential, episode.MediaID, episode.Number); err != nil {
		s.logger.Printf("queue AniList sync media_id=%d episode=%d: %v", episode.MediaID, episode.Number, err)
		return
	}
	active.synced = true
	s.logger.Printf("queued AniList sync media_id=%d episode=%d", episode.MediaID, episode.Number)
	s.launch(func() {
		flushCtx, cancel := context.WithTimeout(s.rootCtx, 30*time.Second)
		defer cancel()
		s.FlushSync(flushCtx)
	})
}

func (s *Service) FlushSync(ctx context.Context) {
	if !s.syncConfigured() {
		return
	}
	unlock, err := s.state.LockSync(ctx)
	if err != nil {
		s.logSyncLockError(ctx, err)
		return
	}
	defer unlock()
	client, credential, err := s.sync.Pin()
	if err != nil {
		s.logSyncCredentialError(err)
		return
	}
	viewer, err := client.Viewer(ctx)
	if err != nil {
		s.logger.Printf("verify AniList viewer for progress sync: %v", err)
		return
	}
	items, err := s.state.PendingSyncs(ctx, credential, viewer.ID, 32, s.config.Sync.Conflict == "highest")
	if err != nil {
		s.logger.Printf("read AniList sync queue: %v", err)
		return
	}
	for _, item := range items {
		if ctx.Err() != nil {
			return
		}
		if err := s.pushSync(ctx, client, item); err != nil {
			s.logger.Printf("sync AniList media_id=%d episode=%d: %v", item.MediaID, item.Episode, err)
			// Keep upstream error text out of persistent queue state.
			if err := s.state.RecordSyncFailure(ctx, item.ID, "AniList progress sync failed"); err != nil {
				s.logger.Printf("record AniList sync failure: %v", err)
			}
			continue
		}
		if err := s.state.CompleteSync(ctx, viewer.ID, item); err != nil {
			s.logger.Printf("clear AniList sync item: %v", err)
		}
	}
}

func (s *Service) logSyncLockError(ctx context.Context, err error) {
	if ctx.Err() == nil {
		s.logger.Printf("lock AniList sync: %v", err)
	}
}

func (s *Service) logSyncCredentialError(err error) {
	if !errors.Is(err, anilist.ErrNotSignedIn) {
		s.logger.Printf("read AniList credential: %v", err)
	}
}

func (s *Service) pushSync(ctx context.Context, client anilist.Authenticated, item store.SyncItem) error {
	remote, found, err := client.ListEntry(ctx, item.MediaID)
	if err != nil {
		return err
	}
	target := item.Episode
	switch s.config.Sync.Conflict {
	case "highest":
		target = item.PeakEpisode
		if found && remote.Progress > target {
			target = remote.Progress
		}
	case "remote":
		if found {
			s.logger.Printf("AniList progress kept media_id=%d remote=%d local=%d", item.MediaID, remote.Progress, item.Episode)
			return nil
		}
	}
	status := "CURRENT"
	total, err := s.totalEpisodes(ctx, item.MediaID)
	if err != nil {
		return err
	}
	if total > 0 && target >= total {
		status = "COMPLETED"
	}
	if found && remote.Progress == target && (status != "COMPLETED" || remote.Status == "COMPLETED") {
		return nil
	}
	entry, err := client.SaveProgress(ctx, item.MediaID, target, status)
	if err != nil {
		return err
	}
	s.logger.Printf("AniList progress synced media_id=%d episode=%d status=%s", item.MediaID, entry.Progress, entry.Status)
	return nil
}

func (s *Service) totalEpisodes(ctx context.Context, mediaID int) (int, error) {
	s.cacheMu.RLock()
	media, ok := s.media[mediaID]
	s.cacheMu.RUnlock()
	if ok {
		return media.Episodes, nil
	}
	media, err := s.anilist.Get(ctx, mediaID)
	if err != nil {
		return 0, fmt.Errorf("look up media %d for sync status: %w", mediaID, err)
	}
	s.cacheMu.Lock()
	s.media[mediaID] = media
	s.cacheMu.Unlock()
	return media.Episodes, nil
}

func (p *activePlayback) stop() {
	p.closeOnce.Do(func() {
		p.cancel()
		p.session.Close()
	})
}

func (s *Service) navigate(active *activePlayback, delta int, saveCurrent bool) {
	index := active.index
	if n := len(active.pending); n > 0 {
		index = active.pending[n-1].index
	}
	target := index + delta
	if target < 0 || target >= len(active.episodes) {
		_ = active.session.ShowText(active.ctx, "No adjacent episode available")
		return
	}
	if saveCurrent && active.entryID != 0 && !active.complete {
		s.saveProgress(active, false)
	}
	episode := active.episodes[target]
	stream, episode, err := s.resolveEpisodeStream(active.ctx, episode, nil, active.provider)
	if err != nil {
		s.logger.Printf("navigate to episode %d: %v", episode.Number, err)
		_ = active.session.ShowText(active.ctx, "Could not resolve episode "+fmt.Sprint(episode.Number))
		return
	}
	malID := s.mediaMALID(active.ctx, episode)
	start := s.resumePosition(active.ctx, episode)
	if err := s.loadEpisode(active, episode, stream, start, malID); err != nil {
		s.logger.Printf("load episode %d: %v", episode.Number, err)
		_ = active.session.ShowText(active.ctx, "Could not load episode "+fmt.Sprint(episode.Number))
		return
	}
	s.cancelNextPrefetch(active)
	s.logger.Printf("playback navigated media_id=%d episode=%d", episode.MediaID, episode.Number)
	_ = active.session.ShowText(active.ctx, fmt.Sprintf("Episode %d", episode.Number))
}

func (s *Service) loadEpisode(active *activePlayback, episode Episode, stream mpv.Stream, start float64, malID int) error {
	s.logger.Printf("stream served provider=%s media_id=%d episode=%d", episode.Provider, episode.MediaID, episode.Number)
	entryID, err := active.session.Load(active.ctx, stream, episode.Title, start)
	if err != nil {
		s.invalidateStreams(episode)
		return err
	}
	active.pending = append(active.pending, pendingEpisode{
		entryID: entryID, index: episodeIndex(active.episodes, episode.Number),
		episode: episode, start: start, malID: malID,
	})
	return nil
}

func (active *activePlayback) activatePending(entryID int64) bool {
	for i, pending := range active.pending {
		if pending.entryID == entryID {
			// mpv can replace a queued entry without ever starting it.
			active.pending = active.pending[i+1:]
			active.activateEpisode(pending)
			return true
		}
	}
	return false
}

func (active *activePlayback) activateEpisode(pending pendingEpisode) {
	active.entryID = pending.entryID
	active.index = pending.index
	active.episodes[active.index] = pending.episode
	active.startPosition, active.position = pending.start, pending.start
	active.positionKnown = false
	active.duration = 0
	active.hasProgress = false
	active.loaded = false
	active.malID = pending.malID
	active.lastSaved = time.Now()
	active.skipTimes = nil
	active.skipLoaded = false
	active.skipped = make(map[int]bool)
	active.complete = false
	active.synced = false
	active.nextTriggered = false
	active.ended = false
	active.nextGeneration++
}

func (s *Service) mediaMALID(ctx context.Context, episode Episode) int {
	if !s.config.Skip.Enabled || s.skips == nil {
		return 0
	}
	s.cacheMu.RLock()
	media, found := s.media[episode.MediaID]
	s.cacheMu.RUnlock()
	if !found {
		if s.anilist == nil {
			return 0
		}
		var err error
		media, err = s.anilist.Get(ctx, episode.MediaID)
		if err != nil {
			s.logger.Printf("load AniSkip media media_id=%d: %v", episode.MediaID, err)
			return 0
		}
		s.cacheMu.Lock()
		s.media[episode.MediaID] = media
		s.cacheMu.Unlock()
	}
	return media.IDMal
}

func (s *Service) fetchSkipTimes(ctx context.Context, malID int, episode Episode, duration float64) []aniskip.SkipTime {
	if malID <= 0 || duration <= 0 {
		return nil
	}
	skipCtx, cancel := context.WithTimeout(ctx, 3*time.Second)
	defer cancel()
	times, err := s.skips.SkipTimes(skipCtx, malID, episode.Number, duration)
	if err != nil {
		s.logger.Printf("load AniSkip times media_id=%d episode=%d: %v", episode.MediaID, episode.Number, err)
		return nil
	}
	return times
}

func (s *Service) autoSkip(active *activePlayback) {
	if !active.loaded {
		return
	}
	for index, skip := range active.skipTimes {
		if active.skipped[index] || !s.skipTypeEnabled(skip.Type) {
			continue
		}
		start := max(0, skip.Start-s.config.Skip.MarginSeconds)
		if active.position < start || active.position >= skip.End {
			continue
		}
		if s.seekSkip(active, index, skip) {
			return
		}
	}
}

func (s *Service) manualSkip(active *activePlayback) {
	for index, skip := range active.skipTimes {
		if active.skipped[index] || !s.skipTypeEnabled(skip.Type) || active.position >= skip.End+s.config.Skip.MarginSeconds {
			continue
		}
		if s.seekSkip(active, index, skip) {
			return
		}
	}
	_ = active.session.ShowText(active.ctx, "No intro or outro to skip")
}

func (s *Service) seekSkip(active *activePlayback, index int, skip aniskip.SkipTime) bool {
	seeker, ok := active.session.(interface {
		Seek(context.Context, float64) error
	})
	if !ok {
		s.logger.Printf("skip unavailable: mpv session does not support seeking")
		return false
	}
	target := skip.End + s.config.Skip.MarginSeconds
	if err := seeker.Seek(active.ctx, target); err != nil {
		s.logger.Printf("skip %s at %.3f: %v", skip.Type, target, err)
		return false
	}
	if active.skipped == nil {
		active.skipped = make(map[int]bool)
	}
	active.position = target
	active.skipped[index] = true
	_ = active.session.ShowText(active.ctx, "Skipped "+skipLabel(skip.Type))
	return true
}

func (s *Service) skipTypeEnabled(kind string) bool {
	switch kind {
	case aniskip.Opening:
		return s.config.Skip.Intro
	case aniskip.Ending:
		return s.config.Skip.Outro
	default:
		return false
	}
}

func skipLabel(kind string) string {
	if kind == aniskip.Ending {
		return "outro"
	}
	return "intro"
}

func (s *Service) invalidateStreams(episode Episode) {
	if client, ok := s.providers[episode.Provider].(streamInvalidator); ok {
		client.InvalidateStreams(provider.Episode{
			ShowID: episode.ProviderID, Number: episode.Number, Value: episode.Value,
		}, s.config.Translation, s.config.PreferredQuality)
	}
}

func (s *Service) resolveStream(ctx context.Context, episode Episode) (mpv.Stream, Episode, error) {
	return s.resolveEpisodeStream(ctx, episode, nil, "")
}

func (s *Service) resolveEpisodeStream(ctx context.Context, episode Episode, exactMAL *anilist.Media, pinned string) (mpv.Stream, Episode, error) {
	ctx = streamlog.WithResolution(ctx, s.logger, episode.MediaID, episode.Number, s.config.Translation)
	ctx, cancel := context.WithCancelCause(ctx)
	stopRootCancel := context.AfterFunc(s.rootCtx, func() { cancel(context.Cause(s.rootCtx)) })
	defer func() {
		// Serving resources belong to provider clients, not lookup contexts.
		stopRootCancel()
		cancel(nil)
	}()
	if s.rootCtx.Err() != nil {
		cancel(context.Cause(s.rootCtx))
	}
	if err := ctx.Err(); err != nil {
		return mpv.Stream{}, episode, err
	}
	names := s.providerNames()
	if pinned != "" {
		names = []string{pinned}
	}
	if len(names) == 0 {
		return mpv.Stream{}, episode, fmt.Errorf("no configured provider can serve episode %d", episode.Number)
	}
	// Populate media once, before provider workers can race on an AniList miss.
	var media anilist.Media
	var mediaErr error
	if exactMAL == nil {
		for _, name := range names {
			if name != episode.Provider && s.providers[name] != nil {
				media, mediaErr = s.mediaFor(ctx, episode.MediaID)
				break
			}
		}
	}
	if err := ctx.Err(); err != nil {
		return mpv.Stream{}, episode, err
	}
	type result struct {
		index   int
		stream  provider.Stream
		episode Episode
		reason  string
	}
	// Each worker sends once; abandoned results never hold up cancellation or Close.
	results := make(chan result, len(names))
	cancels := make([]context.CancelCauseFunc, len(names))
	for index, name := range names {
		attemptCtx, attemptCancel := context.WithCancelCause(streamlog.WithProvider(ctx, name))
		cancels[index] = attemptCancel
		if !s.launch(func() {
			out := result{index: index, episode: episode}
			var err error
			finish := streamlog.Start(attemptCtx, "provider", "resolve")
			defer func() {
				status, reason := streamlog.Outcome(attemptCtx, err)
				if status == "failed" {
					reason = out.reason
					switch reason {
					case "provider_unavailable", "episode_unavailable", "no_stream":
						status = "unavailable"
					}
				}
				finish(status, reason)
				results <- out
			}()
			select {
			case s.providerSlots <- struct{}{}:
				defer func() { <-s.providerSlots }()
			case <-attemptCtx.Done():
				return
			}
			if attemptCtx.Err() != nil {
				return
			}
			client := s.providers[name]
			if client == nil {
				out.reason = "provider_unavailable"
				err = fmt.Errorf("provider is unavailable")
				return
			}
			if exactMAL != nil || name != episode.Provider {
				if mediaErr != nil {
					out.reason, err = "media_failed", mediaErr
					return
				}
				if exactMAL != nil {
					var ok bool
					out.episode, out.reason, ok, err = s.malEpisode(attemptCtx, *exactMAL, name, episode.Number)
					if !ok {
						out.reason, err = "episode_unavailable", fmt.Errorf("provider cannot look up the exact MAL episode")
					}
				} else {
					out.episode, out.reason, err = s.providerEpisode(attemptCtx, media, name, episode.Number)
				}
				if err != nil || attemptCtx.Err() != nil {
					return
				}
			}
			var streams []provider.Stream
			streams, err = client.Streams(attemptCtx, provider.Episode{
				ShowID: out.episode.ProviderID, Number: out.episode.Number, Value: out.episode.Value,
			}, s.config.Translation, s.config.PreferredQuality)
			if err != nil {
				out.reason = "streams_failed"
				return
			}
			if attemptCtx.Err() != nil {
				return
			}
			for _, stream := range streams {
				parsed, parseErr := url.Parse(stream.URL)
				if parseErr != nil || parsed.Hostname() == "" || strings.ContainsAny(stream.URL, " \t\r\n") {
					continue
				}
				if parsed.Scheme != "http" && parsed.Scheme != "https" {
					continue
				}
				out.stream = stream
				return
			}
			out.reason = "no_stream"
			if len(streams) > 0 {
				out.reason = "invalid_stream"
			}
			err = fmt.Errorf("no playable streams")
		}) {
			return mpv.Stream{}, episode, context.Canceled
		}
	}
	failures := make([]string, len(names))
	for range names {
		select {
		case <-ctx.Done():
			return mpv.Stream{}, episode, ctx.Err()
		case out := <-results:
			if err := ctx.Err(); err != nil {
				return mpv.Stream{}, episode, err
			}
			if out.stream.URL != "" {
				for index, stop := range cancels {
					if index != out.index {
						stop(streamlog.ErrWinnerSelected)
					}
				}
				streamlog.Selected(streamlog.WithProvider(ctx, names[out.index]), out.stream.Source)
				return mpv.Stream{URL: out.stream.URL, Headers: out.stream.Headers, Subtitle: out.stream.Subtitle}, out.episode, nil
			}
			failures[out.index] = names[out.index] + ": " + out.reason
		}
	}
	return mpv.Stream{}, episode, fmt.Errorf("resolve episode %d stream: %s", episode.Number, strings.Join(failures, "; "))
}

func (s *Service) availableEpisodes(ctx context.Context, mediaID int) ([]Episode, error) {
	s.cacheMu.RLock()
	episodes := append([]Episode(nil), s.episodes[mediaID]...)
	s.cacheMu.RUnlock()
	if len(episodes) > 0 {
		return episodes, nil
	}
	return s.Episodes(ctx, mediaID)
}

func (s *Service) mediaFor(ctx context.Context, mediaID int) (anilist.Media, error) {
	s.cacheMu.RLock()
	media, ok := s.media[mediaID]
	s.cacheMu.RUnlock()
	if !ok {
		var err error
		if s.anilist != nil {
			media, err = s.anilist.Get(ctx, mediaID)
		}
		if err != nil || s.anilist == nil {
			if cached, found, cacheErr := s.cachedMedia(ctx, mediaID); cacheErr == nil && found {
				s.logger.Printf("AniList media unavailable, using cached media media_id=%d", mediaID)
				media = cached
			} else if err != nil {
				return anilist.Media{}, err
			} else if cacheErr != nil {
				return anilist.Media{}, cacheErr
			} else {
				return anilist.Media{}, fmt.Errorf("media %d is not cached", mediaID)
			}
		}
		s.cacheMu.Lock()
		s.media[mediaID] = media
		s.cacheMu.Unlock()
	}
	return media, nil
}

func (s *Service) cachedMedia(ctx context.Context, mediaID int) (anilist.Media, bool, error) {
	if s.state == nil {
		return anilist.Media{}, false, nil
	}
	item, found, err := s.state.CachedMedia(ctx, mediaID)
	if err != nil || !found {
		return anilist.Media{}, found, err
	}
	return mediaFromStore(item), true, nil
}

func (s *Service) providerNames() []string {
	configured := s.config.Providers
	if configured == nil && s.config.Provider != "" {
		configured = []string{s.config.Provider}
	}
	seen := make(map[string]bool, len(configured))
	result := make([]string, 0, len(configured))
	for _, name := range configured {
		name = strings.ToLower(strings.TrimSpace(name))
		if name == "" || seen[name] {
			continue
		}
		seen[name] = true
		result = append(result, name)
	}
	return result
}

func (s *Service) resolveProvider(ctx context.Context, media anilist.Media, name string) (provider.Anime, error) {
	mediaID := media.ID
	client := s.providers[name]
	if client == nil {
		return provider.Anime{}, fmt.Errorf("provider %q is unavailable", name)
	}
	mappingKey := name
	if name == "allanime" {
		// Older entries may have been matched despite a conflicting AniList ID.
		mappingKey = "allanime:v3"
	}
	if s.state != nil {
		providerID, found, err := s.state.ProviderMapping(ctx, mediaID, mappingKey)
		if err != nil {
			s.logger.Printf("provider mapping media_id=%d reason=mapping_load_failed", mediaID)
		} else if found {
			return provider.Anime{ID: providerID, AniListID: mediaID}, nil
		}
	}
	if ctx.Err() != nil {
		return provider.Anime{}, ctx.Err()
	}
	aliases := []string{media.English, media.Romaji, media.Native, media.Title}
	aliases = append(aliases, media.Synonyms...)
	match, err := client.Match(ctx, mediaID, aliases, s.config.Translation)
	if err != nil {
		return provider.Anime{}, fmt.Errorf("match %s title for AniList %d: %w", name, mediaID, err)
	}
	if ctx.Err() != nil {
		return provider.Anime{}, ctx.Err()
	}
	if s.state != nil {
		if err := s.state.SaveProviderMapping(ctx, mediaID, mappingKey, match.ID); err != nil {
			s.logger.Printf("provider mapping media_id=%d reason=mapping_save_failed", mediaID)
		}
	}
	return match, nil
}

func (s *Service) providerEpisode(ctx context.Context, media anilist.Media, name string, number int) (Episode, string, error) {
	providerAnime, err := s.resolveProvider(ctx, media, name)
	if err != nil {
		// A new season may already have an ID-addressed player before its
		// title reaches the catalogue. Use AniList's MAL ID rather than guessing
		// a title or season offset.
		if episode, reason, ok, lookupErr := s.malEpisode(ctx, media, name, number); ok {
			return episode, reason, lookupErr
		}
		return Episode{}, "match_failed", err
	}
	if ctx.Err() != nil {
		return Episode{}, "match_failed", ctx.Err()
	}
	items, err := s.providers[name].Episodes(ctx, providerAnime, s.config.Translation)
	if err == nil && len(items) == 0 {
		err = fmt.Errorf("provider returned no episodes")
	}
	if err != nil {
		// A matched catalogue entry can list only players the provider does not
		// support; its MAL-addressed player may still serve the episode.
		if episode, reason, ok, lookupErr := s.malEpisode(ctx, media, name, number); ok && lookupErr == nil {
			return episode, reason, nil
		}
		return Episode{}, "episodes_failed", err
	}
	var selected provider.Episode
	valid := false
	for _, item := range items {
		if item.Number <= 0 {
			continue
		}
		valid = true
		if item.Number == number {
			selected = item
			break
		}
	}
	if !valid {
		return Episode{}, "episodes_failed", fmt.Errorf("provider returned no valid episodes")
	}
	if selected.Number == 0 {
		lookup, ok := s.providers[name].(provider.EpisodeLookup)
		if !ok {
			return Episode{}, "episode_unavailable", fmt.Errorf("episode is unavailable")
		}
		selected, err = lookup.LookupEpisode(ctx, providerAnime, number, s.config.Translation)
		if err != nil {
			if episode, reason, ok, lookupErr := s.malEpisode(ctx, media, name, number); ok && lookupErr == nil {
				return episode, reason, nil
			}
			return Episode{}, "episode_unavailable", err
		}
		if selected.Number != number || selected.ShowID == "" || selected.Value == "" {
			return Episode{}, "episodes_failed", fmt.Errorf("provider lookup returned an invalid episode")
		}
	}
	if err := ctx.Err(); err != nil {
		return Episode{}, "episodes_failed", err
	}
	providerID := providerAnime.ID
	if selected.ShowID != "" {
		providerID = selected.ShowID
	}
	return Episode{
		MediaID: media.ID, Number: selected.Number,
		Title:    fmt.Sprintf("%s - Episode %d", media.Title, selected.Number),
		Provider: name, ProviderID: providerID, Value: selected.Value,
	}, "", nil
}

// malEpisode resolves an episode through a provider's MAL-addressed player.
// ok is false when the provider or media cannot use that route. The MAL player
// route is itself the authority on whether this episode exists. AniList's
// aired-episode count can be stale or unavailable (in particular for newly
// split seasons), so do not let that metadata block an exact-ID lookup; the
// provider confirms the route and Streams validates that it contains playable
// media before returning it.
func (s *Service) malEpisode(ctx context.Context, media anilist.Media, name string, number int) (Episode, string, bool, error) {
	lookup, ok := s.providers[name].(provider.MALEpisodeLookup)
	if ctx.Err() != nil || !ok || media.IDMal <= 0 || number <= 0 {
		return Episode{}, "", false, nil
	}
	finish := streamlog.Start(ctx, "mal", "episode_lookup")
	selected, err := lookup.LookupMALEpisode(ctx, media.IDMal, number, s.config.Translation)
	if ctx.Err() != nil {
		err = ctx.Err()
	}
	if err == nil && (selected.Number != number || selected.ShowID != strconv.Itoa(media.IDMal) || selected.Value == "") {
		err = fmt.Errorf("provider MAL lookup returned an invalid episode")
	}
	finish(streamlog.Outcome(ctx, err))
	if err != nil {
		return Episode{}, "episode_unavailable", true, err
	}
	return Episode{
		MediaID: media.ID, Number: number,
		Title:    fmt.Sprintf("%s - Episode %d", media.Title, number),
		Provider: name, ProviderID: selected.ShowID, Value: selected.Value,
	}, "", true, nil
}

func (s *Service) resumePosition(ctx context.Context, episode Episode) float64 {
	if !s.config.Resume || s.state == nil {
		return 0
	}
	progress, found, err := s.state.Progress(ctx, episode.MediaID, episode.Number)
	if err != nil {
		s.logger.Printf("load watch progress result_id=%s: %v", episode.ResultID(), err)
		return 0
	}
	if !found || progress.Complete {
		return 0
	}
	return max(0, progress.Position-s.config.ResumeRewind)
}

func (s *Service) saveProgress(active *activePlayback, complete bool) {
	active.complete = complete
	if (!complete && !active.hasProgress) || s.state == nil || active.index < 0 || active.index >= len(active.episodes) {
		return
	}
	episode := active.episodes[active.index]
	ctx, cancel := context.WithTimeout(context.WithoutCancel(active.ctx), 2*time.Second)
	defer cancel()
	if err := s.state.SaveProgress(ctx, store.Progress{
		MediaID: episode.MediaID, Episode: episode.Number,
		Position: active.position, Duration: active.duration, Complete: complete,
	}); err != nil {
		s.logger.Printf("save watch progress result_id=%s: %v", episode.ResultID(), err)
		return
	}
	active.lastSaved = time.Now()
	s.notifyChange()
}

func episodeIndex(episodes []Episode, number int) int {
	for index, episode := range episodes {
		if episode.Number == number {
			return index
		}
	}
	return -1
}

func mediaFromAniList(item anilist.Media) Media {
	aliases := []string{item.English, item.Romaji, item.Native}
	aliases = append(aliases, item.Synonyms...)
	return Media{
		ID: item.ID, Title: item.Title, Format: item.Format, Episodes: item.Episodes,
		CoverURL: item.CoverURL, Aliases: aliases,
	}
}

func mediaFromStore(item store.MediaInfo) anilist.Media {
	return anilist.Media{
		ID: item.ID, Title: item.Title, Episodes: item.Episodes, CoverURL: item.PreviewPath,
		AiredEpisodes: item.AiredEpisodes,
	}
}
