package anime

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/aniskip"
	"tarragon-anime/internal/mpv"
	"tarragon-anime/internal/provider"
	"tarragon-anime/internal/provider/allanime"
	"tarragon-anime/internal/store"
)

type navigationProvider struct{}

func (navigationProvider) Match(_ context.Context, id int, _ []string, _ string) (allanime.Anime, error) {
	return allanime.Anime{ID: "show", Name: "Frieren", AniListID: id}, nil
}

func (navigationProvider) Episodes(context.Context, allanime.Anime, string) ([]allanime.Episode, error) {
	return []allanime.Episode{
		{ShowID: "show", Number: 1, Value: "1"},
		{ShowID: "show", Number: 2, Value: "2"},
		{ShowID: "show", Number: 3, Value: "3"},
	}, nil
}

func (navigationProvider) Streams(_ context.Context, episode allanime.Episode, _, _ string) ([]allanime.Stream, error) {
	return []allanime.Stream{{URL: fmt.Sprintf("https://video.test/%d.m3u8", episode.Number)}}, nil
}

type autoNextProvider struct {
	mu          sync.Mutex
	episodes    []int
	streamCalls []int
	errors      map[int]error
	blockFirst  chan struct{}
	started     chan struct{}
	canceled    chan struct{}
	finish      chan struct{}
}

func (p *autoNextProvider) Match(_ context.Context, id int, _ []string, _ string) (allanime.Anime, error) {
	return allanime.Anime{ID: "show", Name: "Frieren", AniListID: id}, nil
}

func (p *autoNextProvider) Episodes(context.Context, allanime.Anime, string) ([]allanime.Episode, error) {
	result := make([]allanime.Episode, 0, len(p.episodes))
	for _, number := range p.episodes {
		result = append(result, allanime.Episode{ShowID: "show", Number: number, Value: fmt.Sprint(number)})
	}
	return result, nil
}

func (p *autoNextProvider) Streams(ctx context.Context, episode allanime.Episode, _, _ string) ([]allanime.Stream, error) {
	p.mu.Lock()
	p.streamCalls = append(p.streamCalls, episode.Number)
	firstBlocked := episode.Number == 2 && len(p.streamCalls) == 2 && p.blockFirst != nil
	p.mu.Unlock()
	if firstBlocked {
		close(p.started)
		select {
		case <-p.blockFirst:
		case <-ctx.Done():
			if p.canceled != nil {
				close(p.canceled)
			}
			if p.finish != nil {
				<-p.finish
			}
			return nil, ctx.Err()
		}
	}
	if err := p.errors[episode.Number]; err != nil {
		return nil, err
	}
	return []allanime.Stream{{
		URL:      fmt.Sprintf("https://video.test/%d.m3u8", episode.Number),
		Subtitle: fmt.Sprintf("https://sub.test/%d.ass", episode.Number),
	}}, nil
}

func (p *autoNextProvider) callsFor(number int) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	count := 0
	for _, call := range p.streamCalls {
		if call == number {
			count++
		}
	}
	return count
}

type loadCall struct {
	stream mpv.Stream
	title  string
	start  float64
}

type fakeSession struct {
	events chan mpv.Event

	mu       sync.Mutex
	loads    []loadCall
	seeks    []float64
	messages []string
	closed   bool
	closedCh chan struct{}
	loadErr  error
}

func newFakeSession() *fakeSession {
	return &fakeSession{events: make(chan mpv.Event, 16), closedCh: make(chan struct{})}
}

func (s *fakeSession) Events() <-chan mpv.Event { return s.events }

func (s *fakeSession) InitialEntryID() int64 { return 1 }

func (s *fakeSession) Load(_ context.Context, stream mpv.Stream, title string, start float64) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.loads = append(s.loads, loadCall{stream: stream, title: title, start: start})
	return int64(len(s.loads) + 1), s.loadErr
}

func (s *fakeSession) Seek(_ context.Context, position float64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.seeks = append(s.seeks, position)
	return nil
}

func (s *fakeSession) ShowText(_ context.Context, message string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.messages = append(s.messages, message)
	return nil
}

func (s *fakeSession) Close() {
	s.mu.Lock()
	if !s.closed {
		s.closed = true
		close(s.closedCh)
	}
	s.mu.Unlock()
}

func (s *fakeSession) loadCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.loads)
}

func (s *fakeSession) lastLoad() loadCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.loads[len(s.loads)-1]
}

func (s *fakeSession) seekCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.seeks)
}

func (s *fakeSession) lastSeek() float64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.seeks[len(s.seeks)-1]
}

func (s *fakeSession) messagesCopy() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.messages...)
}

func (s *fakeSession) isClosed() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.closed
}

type fakeSkipClient struct {
	times []aniskip.SkipTime
}

func (c fakeSkipClient) SkipTimes(context.Context, int, int, float64) ([]aniskip.SkipTime, error) {
	return c.times, nil
}

type fakePlayer struct {
	session *fakeSession
	start   float64
	plays   int
	err     error
}

func (p *fakePlayer) Play(_ context.Context, _ mpv.Stream, _ string, start float64) (mpv.SessionController, error) {
	p.start = start
	p.plays++
	return p.session, p.err
}

type memoryState struct {
	mu       sync.Mutex
	mappings map[int]map[string]string
	progress map[[2]int]store.Progress
	media    map[int]store.MediaInfo
	queue    []queuedSync
	syncLock chan struct{}
	nextID   int64
	failures []string
	enqueue  error
}

type queuedSync struct {
	store.SyncItem
	credential string
}

func newMemoryState() *memoryState {
	return &memoryState{
		mappings: make(map[int]map[string]string),
		progress: make(map[[2]int]store.Progress),
		media:    make(map[int]store.MediaInfo),
		syncLock: make(chan struct{}, 1),
	}
}

func (s *memoryState) SaveMedia(_ context.Context, media store.MediaInfo) error {
	s.mu.Lock()
	s.media[media.ID] = media
	s.mu.Unlock()
	return nil
}

func (s *memoryState) SaveMediaSummary(_ context.Context, media store.MediaInfo) (int, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if cached, found := s.media[media.ID]; found && media.AiredEpisodes < 0 {
		media.AiredEpisodes = cached.AiredEpisodes
	}
	s.media[media.ID] = media
	return media.AiredEpisodes, nil
}

func (s *memoryState) CachedMedia(_ context.Context, mediaID int) (store.MediaInfo, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	media, found := s.media[mediaID]
	return media, found, nil
}

func (s *memoryState) SearchMedia(_ context.Context, query string) ([]store.MediaInfo, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	query = strings.ToLower(query)
	var result []store.MediaInfo
	for _, media := range s.media {
		if strings.Contains(strings.ToLower(media.Title), query) {
			result = append(result, media)
		}
	}
	return result, nil
}

func (s *memoryState) MediaProgress(_ context.Context, mediaID int) (store.Progress, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var latest store.Progress
	found := false
	for key, progress := range s.progress {
		if key[0] == mediaID && (!found || progress.Episode > latest.Episode) {
			latest, found = progress, true
		}
	}
	return latest, found, nil
}

func (s *memoryState) ResumeEntries(_ context.Context, _ int) ([]store.ResumeEntry, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var entries []store.ResumeEntry
	for key, progress := range s.progress {
		media := s.media[key[0]]
		entries = append(entries, store.ResumeEntry{
			MediaID: key[0], Title: media.Title, TotalEpisodes: media.Episodes,
			Episode: progress.Episode, Position: progress.Position, Complete: progress.Complete,
		})
	}
	return entries, nil
}

func (s *memoryState) EnqueueSync(_ context.Context, credential string, mediaID, episode int) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.enqueue != nil {
		return s.enqueue
	}
	peak := episode
	for i, item := range s.queue {
		if item.credential == credential && item.MediaID == mediaID {
			peak = max(peak, item.PeakEpisode)
			s.queue = append(s.queue[:i], s.queue[i+1:]...)
			break
		}
	}
	s.nextID++
	s.queue = append(s.queue, queuedSync{
		SyncItem:   store.SyncItem{ID: s.nextID, MediaID: mediaID, Episode: episode, PeakEpisode: peak},
		credential: credential,
	})
	return nil
}

func (s *memoryState) LockSync(ctx context.Context) (func(), error) {
	select {
	case s.syncLock <- struct{}{}:
		return func() { <-s.syncLock }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (s *memoryState) PendingSyncs(_ context.Context, credential string, _, _ int, _ bool) ([]store.SyncItem, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var items []store.SyncItem
	for _, item := range s.queue {
		if item.credential == credential {
			items = append(items, item.SyncItem)
		}
	}
	return items, nil
}

func (s *memoryState) CompleteSync(_ context.Context, _ int, completed store.SyncItem) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	remaining := s.queue[:0]
	for _, item := range s.queue {
		if item.ID != completed.ID {
			remaining = append(remaining, item)
		}
	}
	s.queue = remaining
	return nil
}

func (s *memoryState) RecordSyncFailure(_ context.Context, id int64, reason string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	for i := range s.queue {
		if s.queue[i].ID == id {
			s.queue[i].Attempts++
			s.failures = append(s.failures, reason)
			break
		}
	}
	return nil
}

func (s *memoryState) pendingCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.queue)
}

func (s *memoryState) ProviderMapping(_ context.Context, mediaID int, name string) (string, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	mapping, found := s.mappings[mediaID][name]
	return mapping, found, nil
}

func (s *memoryState) SaveProviderMapping(_ context.Context, mediaID int, name, providerID string) error {
	s.mu.Lock()
	if s.mappings[mediaID] == nil {
		s.mappings[mediaID] = make(map[string]string)
	}
	s.mappings[mediaID][name] = providerID
	s.mu.Unlock()
	return nil
}

func (s *memoryState) Progress(_ context.Context, mediaID, episode int) (store.Progress, bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	progress, ok := s.progress[[2]int{mediaID, episode}]
	return progress, ok, nil
}

func (s *memoryState) SaveProgress(_ context.Context, progress store.Progress) error {
	s.mu.Lock()
	s.progress[[2]int{progress.MediaID, progress.Episode}] = progress
	s.mu.Unlock()
	return nil
}

func (s *memoryState) saved(mediaID, episode int) store.Progress {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.progress[[2]int{mediaID, episode}]
}

type blockingSaveState struct {
	*memoryState
	started chan struct{}
	release chan struct{}
}

func (s *blockingSaveState) SaveProgress(ctx context.Context, progress store.Progress) error {
	select {
	case s.started <- struct{}{}:
	default:
	}
	<-s.release
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.memoryState.SaveProgress(ctx, progress)
}

func TestCloseWaitsForFinalProgressSave(t *testing.T) {
	session := newFakeSession()
	state := &blockingSaveState{
		memoryState: newMemoryState(),
		started:     make(chan struct{}, 1),
		release:     make(chan struct{}),
	}
	config := DefaultConfig()
	config.AutoNext = false
	service := NewService(&cachingAniList{}, navigationProvider{}, &fakePlayer{session: session}, state, nil, nil, config, nil)
	startTestPlayback(t, service)

	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 40}
	session.events <- mpv.Event{Type: mpv.EventSkip, EntryID: 1}
	waitFor(t, func() bool { return len(session.messagesCopy()) == 1 })

	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	select {
	case <-state.started:
	case <-time.After(time.Second):
		t.Fatal("final progress save did not start")
	}
	select {
	case <-closed:
		t.Fatal("Close returned before final progress was persisted")
	default:
	}
	close(state.release)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not return after final progress was persisted")
	}
	if progress := state.saved(154587, 1); progress.Position != 40 || progress.Duration != 100 || progress.Complete {
		t.Fatalf("final progress = %#v", progress)
	}
}

func TestPlaybackAutoNextAndPrevious(t *testing.T) {
	client := &cachingAniList{}
	session := newFakeSession()
	player := &fakePlayer{session: session}
	state := newMemoryState()
	state.progress[[2]int{154587, 1}] = store.Progress{MediaID: 154587, Episode: 1, Position: 42}
	config := DefaultConfig()
	config.ResumeRewind = 5
	service := NewService(client, navigationProvider{}, player, state, nil, nil, config, nil)
	defer service.Close()
	if _, err := service.Search(t.Context(), "frieren"); err != nil {
		t.Fatal(err)
	}
	episodes, err := service.Episodes(t.Context(), 154587)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.PlayEpisode(t.Context(), episodes[0]); err != nil {
		t.Fatal(err)
	}
	if player.start != 37 {
		t.Fatalf("initial resume position = %v, want 37", player.start)
	}

	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 1400}
	session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "eof"}
	waitFor(t, func() bool { return session.loadCount() == 1 })
	if call := session.lastLoad(); call.stream.URL != "https://video.test/2.m3u8" || call.start != 0 {
		t.Fatalf("auto-next load = %#v", call)
	}
	if progress := state.saved(154587, 1); !progress.Complete || progress.Position != 100 || progress.Duration != 1400 {
		t.Fatalf("completed progress = %#v", progress)
	}

	session.events <- mpv.Event{Type: mpv.EventPrevious}
	waitFor(t, func() bool { return session.loadCount() == 2 })
	if call := session.lastLoad(); call.stream.URL != "https://video.test/1.m3u8" || call.start != 0 {
		t.Fatalf("previous load = %#v", call)
	}
}

func TestPlaybackNavigationKeepsQueuedEventsWithTheirEntry(t *testing.T) {
	for _, reason := range []string{"eof", "stop"} {
		t.Run(reason, func(t *testing.T) {
			session, state := newFakeSession(), newMemoryState()
			service := NewService(&cachingAniList{}, navigationProvider{}, &fakePlayer{session: session}, state, nil, nil, DefaultConfig(), nil)
			defer service.Close()
			startTestPlayback(t, service)

			session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
			session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 25}
			session.events <- mpv.Event{Type: mpv.EventNext}
			session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
			session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 50}
			session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: reason}
			session.events <- mpv.Event{Type: mpv.EventStartFile, EntryID: 2}
			session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 2}
			session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "eof"}
			session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 100}
			session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 2, Value: 4}
			close(session.events)
			service.workers.Wait()

			if old := state.saved(154587, 1); old.Position != 50 || old.Duration != 100 || old.Complete != (reason == "eof") {
				t.Fatalf("old progress = %+v", old)
			}
			if next := state.saved(154587, 2); next.Position != 4 || next.Duration != 0 || next.Complete {
				t.Fatalf("replacement progress = %+v", next)
			}
			if session.loadCount() != 1 {
				t.Fatalf("load count = %d, want exactly one navigation", session.loadCount())
			}
		})
	}
}

func TestPlaybackWithoutUsefulProgressPreservesSavedRecord(t *testing.T) {
	for _, mode := range []string{"failed", "idle", "resume-sample", "unloaded-eof"} {
		t.Run(mode, func(t *testing.T) {
			session, state := newFakeSession(), newMemoryState()
			saved := store.Progress{MediaID: 154587, Episode: 1, Position: 50, Duration: 100}
			state.progress[[2]int{saved.MediaID, saved.Episode}] = saved
			player := &fakePlayer{session: session}
			config := DefaultConfig()
			config.ResumeRewind = 5
			service := NewService(&cachingAniList{}, navigationProvider{}, player, state, nil, nil, config, nil)
			defer service.Close()
			startTestPlayback(t, service)

			switch mode {
			case "failed":
				session.events <- mpv.Event{Type: mpv.EventStartFile, EntryID: 1}
				session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "error"}
			case "idle":
				session.events <- mpv.Event{Type: mpv.EventPosition, Value: 0}
			case "unloaded-eof":
				session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "eof"}
			case "resume-sample":
				session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
				session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
				session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: player.start}
			}
			session.events <- mpv.Event{Type: mpv.EventShutdown}
			service.workers.Wait()
			if got := state.saved(saved.MediaID, saved.Episode); got != saved {
				t.Fatalf("progress = %+v, want %+v", got, saved)
			}
		})
	}
}

func TestPlaybackThresholdsOnEitherTelemetryOrder(t *testing.T) {
	for _, test := range []struct {
		name         string
		position     float64
		positionLast bool
		trigger      string
		wantSync     int
	}{
		{name: "prefetch only", position: 80, trigger: "threshold"},
		{name: "duration last", position: 95, trigger: "threshold", wantSync: 1},
		{name: "position last", position: 95, positionLast: true, trigger: "threshold", wantSync: 1},
		{name: "stop is not EOF", position: 95, trigger: "eof"},
	} {
		t.Run(test.name, func(t *testing.T) {
			session, state := newFakeSession(), newMemoryState()
			provider := &autoNextProvider{episodes: []int{1, 2}}
			syncer := &fakeSync{fail: fmt.Errorf("offline")}
			config := DefaultConfig()
			config.AutoNextThresholdPercent = 80
			config.Sync.ThresholdPercent = 90
			config.Sync.Trigger = test.trigger
			service := NewService(&cachingAniList{}, provider, &fakePlayer{session: session}, state, nil, syncer, config, nil)
			defer service.Close()
			startTestPlayback(t, service)

			session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
			position := mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: test.position}
			duration := mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
			if test.positionLast {
				session.events <- duration
				session.events <- position
			} else {
				session.events <- position
				session.events <- duration
			}
			waitFor(t, func() bool { return provider.callsFor(2) == 1 })
			session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "stop"}
			close(session.events)
			service.workers.Wait()

			if saved := state.saved(154587, 1); saved.Position != test.position || saved.Duration != 100 || saved.Complete != (test.position >= 90) {
				t.Fatalf("progress = %+v", saved)
			}
			if pending := state.pendingCount(); pending != test.wantSync || session.loadCount() != 0 {
				t.Fatalf("queued = %v, loads = %d", pending, session.loadCount())
			}
		})
	}
}

func TestPlaybackUnsuccessfulNavigationKeepsPreparedNext(t *testing.T) {
	for _, failure := range []string{"no previous", "resolve", "load"} {
		t.Run(failure, func(t *testing.T) {
			session := newFakeSession()
			provider := &autoNextProvider{episodes: []int{1, 2}}
			service := NewService(&cachingAniList{}, provider, nil, nil, nil, nil, DefaultConfig(), nil)
			defer service.Close()
			episodes, err := service.Episodes(t.Context(), 154587)
			if err != nil {
				t.Fatal(err)
			}
			next := nextResult{episode: episodes[1], stream: mpv.Stream{URL: "https://video.test/prepared.m3u8"}}
			active := &activePlayback{
				ctx: t.Context(), session: session, entryID: 1, loaded: true, episodes: episodes,
				nextTriggered: true, nextReady: &next,
			}
			navigation := mpv.EventNext
			switch failure {
			case "no previous":
				navigation = mpv.EventPrevious
			case "resolve":
				provider.errors = map[int]error{2: fmt.Errorf("stream unavailable")}
			case "load":
				session.loadErr = fmt.Errorf("load failed")
			}
			service.handlePlaybackEvent(active, mpv.Event{Type: navigation})
			if active.nextReady != &next || len(active.pending) != 0 {
				t.Fatal("unsuccessful navigation changed the pending playback")
			}
			session.loadErr = nil
			attempts := session.loadCount()
			service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "eof"})
			if session.loadCount() != attempts+1 || session.lastLoad().stream.URL != next.stream.URL {
				t.Fatalf("real EOF did not load the prepared stream exactly once: %v", session.loads)
			}
		})
	}
}

func TestPlaybackRedirectTracksOnlySingleChild(t *testing.T) {
	for _, children := range []int{1, 2} {
		t.Run(fmt.Sprint(children), func(t *testing.T) {
			session, state := newFakeSession(), newMemoryState()
			service := NewService(&cachingAniList{}, navigationProvider{}, nil, state, nil, &fakeSync{fail: fmt.Errorf("offline")}, DefaultConfig(), nil)
			defer service.Close()
			episodes, err := service.Episodes(t.Context(), 154587)
			if err != nil {
				t.Fatal(err)
			}
			active := &activePlayback{
				ctx: t.Context(), session: session, entryID: 1, episodes: episodes, nextTriggered: true,
				nextReady: &nextResult{episode: episodes[1], stream: mpv.Stream{URL: "https://video.test/next.m3u8"}},
			}
			service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "redirect", InsertID: 10, InsertCount: children})
			for i := 0; i < children; i++ {
				id := int64(10 + i)
				service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventStartFile, EntryID: id})
				service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventFileLoaded, EntryID: id})
				service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventPosition, EntryID: id, Value: 40})
				service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventEndFile, EntryID: id, Reason: "eof"})
			}
			want := 0
			if children == 1 {
				want = 1
			}
			progress := state.saved(154587, 1)
			if progress.Complete != (children == 1) || progress.Position != float64(want*40) {
				t.Fatalf("redirect progress = %+v", progress)
			}
			if pending := state.pendingCount(); pending != want || session.loadCount() != want {
				t.Fatalf("queued = %v, loads = %d", pending, session.loadCount())
			}
		})
	}
}

func TestPlaybackCanDisableAutoNextAndResume(t *testing.T) {
	client := &cachingAniList{}
	session := newFakeSession()
	player := &fakePlayer{session: session}
	state := newMemoryState()
	state.progress[[2]int{154587, 1}] = store.Progress{MediaID: 154587, Episode: 1, Position: 42}
	config := DefaultConfig()
	config.AutoNext = false
	config.Resume = false
	service := NewService(client, navigationProvider{}, player, state, nil, nil, config, nil)
	defer service.Close()
	if _, err := service.Search(t.Context(), "frieren"); err != nil {
		t.Fatal(err)
	}
	episodes, err := service.Episodes(t.Context(), 154587)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.PlayEpisode(t.Context(), episodes[0]); err != nil {
		t.Fatal(err)
	}
	if player.start != 0 {
		t.Fatalf("initial resume position = %v, want 0", player.start)
	}
	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "eof"}
	select {
	case <-session.closedCh:
	case <-time.After(time.Second):
		t.Fatal("playback did not stop after end of file")
	}
	if session.loadCount() != 0 {
		t.Fatalf("load count = %d, want 0", session.loadCount())
	}
}

func TestPlaybackThresholdMarksEpisodeComplete(t *testing.T) {
	client := &cachingAniList{}
	session := newFakeSession()
	player := &fakePlayer{session: session}
	state := newMemoryState()
	config := DefaultConfig()
	config.AutoNext = false
	config.Sync.ThresholdPercent = 90
	service := NewService(client, navigationProvider{}, player, state, nil, nil, config, nil)
	defer service.Close()

	episodes, err := service.Episodes(t.Context(), 154587)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.PlayEpisode(t.Context(), episodes[0]); err != nil {
		t.Fatal(err)
	}
	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 90}
	waitFor(t, func() bool { return state.saved(154587, 1).Complete })
	if progress := state.saved(154587, 1); progress.Position != 90 || progress.Duration != 100 {
		t.Fatalf("threshold progress = %#v", progress)
	}
}

func TestPlaybackAutomaticallySkipsIntroAndManualSkipsOutro(t *testing.T) {
	client := &cachingAniList{}
	session := newFakeSession()
	player := &fakePlayer{session: session}
	config := DefaultConfig()
	config.AutoNext = false
	service := NewService(client, navigationProvider{}, player, nil, nil, nil, config, nil).
		WithSkip(fakeSkipClient{times: []aniskip.SkipTime{
			{Type: aniskip.Opening, Start: 5, End: 20},
			{Type: aniskip.Ending, Start: 80, End: 100},
		}})
	defer service.Close()
	if _, err := service.Search(t.Context(), "frieren"); err != nil {
		t.Fatal(err)
	}
	episodes, err := service.Episodes(t.Context(), 154587)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.PlayEpisode(t.Context(), episodes[0]); err != nil {
		t.Fatal(err)
	}
	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 140}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 6}
	waitFor(t, func() bool { return session.seekCount() == 1 })
	if got := session.lastSeek(); got != 20 {
		t.Fatalf("automatic intro seek = %v, want 20", got)
	}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 50}
	session.events <- mpv.Event{Type: mpv.EventSkip, EntryID: 1}
	waitFor(t, func() bool { return session.seekCount() == 2 })
	if got := session.lastSeek(); got != 100 {
		t.Fatalf("manual outro seek = %v, want 100", got)
	}
}

func TestPlaybackAutoNextPrefetchesAndReusesSession(t *testing.T) {
	client := &cachingAniList{}
	session := newFakeSession()
	player := &fakePlayer{session: session}
	provider := &autoNextProvider{episodes: []int{1, 2, 3}}
	config := DefaultConfig()
	config.AutoNextThresholdPercent = 80
	service := NewService(client, provider, player, nil, nil, nil, config, nil)
	defer service.Close()

	if _, err := service.Search(t.Context(), "frieren"); err != nil {
		t.Fatal(err)
	}
	episodes, err := service.Episodes(t.Context(), 154587)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.PlayEpisode(t.Context(), episodes[0]); err != nil {
		t.Fatal(err)
	}
	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 80}
	waitFor(t, func() bool { return provider.callsFor(2) == 1 })
	if session.loadCount() != 0 {
		t.Fatalf("load count before current episode ends = %d, want 0", session.loadCount())
	}
	session.events <- mpv.Event{Type: mpv.EventEndFile, EntryID: 1, Reason: "eof"}
	waitFor(t, func() bool { return session.loadCount() == 1 })
	if player.plays != 1 {
		t.Fatalf("mpv Play calls = %d, want 1", player.plays)
	}
	call := session.lastLoad()
	if call.stream.URL != "https://video.test/2.m3u8" || call.stream.Subtitle == "" || call.title != "Frieren - Episode 2" || call.start != 0 {
		t.Fatalf("auto-next load = %#v", call)
	}
	if provider.callsFor(2) != 1 || session.isClosed() {
		t.Fatalf("provider calls for episode 2 = %d, closed = %v", provider.callsFor(2), session.isClosed())
	}
}

func TestPlaybackAutoNextFailureLeavesMPVOpen(t *testing.T) {
	client := &cachingAniList{}
	session := newFakeSession()
	provider := &autoNextProvider{
		episodes: []int{1, 2},
		errors:   map[int]error{2: fmt.Errorf("stream unavailable")},
	}
	config := DefaultConfig()
	config.AutoNextThresholdPercent = 80
	service := NewService(client, provider, &fakePlayer{session: session}, nil, nil, nil, config, nil)
	defer service.Close()
	startTestPlayback(t, service)

	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 80}
	waitFor(t, func() bool { return len(session.messagesCopy()) > 0 })
	if got := session.messagesCopy()[0]; got != "Could not prepare next episode" {
		t.Fatalf("failure message = %q", got)
	}
	if session.loadCount() != 0 || session.isClosed() || provider.callsFor(2) != 1 {
		t.Fatalf("loads = %d, closed = %v, provider calls for episode 2 = %d", session.loadCount(), session.isClosed(), provider.callsFor(2))
	}
}

func TestPlaybackAutoNextLastEpisodeLeavesMPVOpen(t *testing.T) {
	client := &cachingAniList{media: &anilist.Media{ID: 154587, Title: "Frieren", Episodes: 28, AiredEpisodes: 1}}
	session := newFakeSession()
	provider := &autoNextProvider{episodes: []int{1}}
	config := DefaultConfig()
	config.AutoNextThresholdPercent = 80
	service := NewService(client, provider, &fakePlayer{session: session}, nil, nil, nil, config, nil)
	defer service.Close()
	startTestPlayback(t, service)

	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 80}
	waitFor(t, func() bool { return len(session.messagesCopy()) > 0 })
	if got := session.messagesCopy()[0]; got != "No next episode available" {
		t.Fatalf("last episode message = %q", got)
	}
	if session.loadCount() != 0 || session.isClosed() {
		t.Fatalf("loads = %d, closed = %v", session.loadCount(), session.isClosed())
	}
}

func TestPlaybackManualNavigationCancelsAutoNextPrefetch(t *testing.T) {
	client := &cachingAniList{}
	session := newFakeSession()
	provider := &autoNextProvider{
		episodes:   []int{1, 2, 3},
		blockFirst: make(chan struct{}),
		started:    make(chan struct{}),
	}
	config := DefaultConfig()
	config.AutoNextThresholdPercent = 80
	service := NewService(client, provider, &fakePlayer{session: session}, nil, nil, nil, config, nil)
	defer service.Close()
	startTestPlayback(t, service)

	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 80}
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("auto-next prefetch did not start")
	}
	session.events <- mpv.Event{Type: mpv.EventNext}
	waitFor(t, func() bool { return session.loadCount() == 1 })
	call := session.lastLoad()
	if call.stream.URL != "https://video.test/2.m3u8" {
		t.Fatalf("manual navigation load = %#v", call)
	}
	if provider.callsFor(2) != 2 || session.isClosed() {
		t.Fatalf("provider calls for episode 2 = %d, closed = %v", provider.callsFor(2), session.isClosed())
	}
}

func TestCloseCancelsAndWaitsForPrefetch(t *testing.T) {
	session := newFakeSession()
	provider := &autoNextProvider{
		episodes:   []int{1, 2},
		blockFirst: make(chan struct{}),
		started:    make(chan struct{}),
		canceled:   make(chan struct{}),
		finish:     make(chan struct{}),
	}
	config := DefaultConfig()
	config.AutoNextThresholdPercent = 80
	service := NewService(&cachingAniList{}, provider, &fakePlayer{session: session}, nil, nil, nil, config, nil)
	startTestPlayback(t, service)
	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 80}
	select {
	case <-provider.started:
	case <-time.After(time.Second):
		t.Fatal("auto-next prefetch did not start")
	}

	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	select {
	case <-provider.canceled:
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel auto-next prefetch")
	}
	select {
	case <-closed:
		t.Fatal("Close returned before auto-next prefetch exited")
	default:
	}
	close(provider.finish)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not return after auto-next prefetch exited")
	}
}

func TestPlaybackEventStreamClosureCancelsPrefetch(t *testing.T) {
	session, state := newFakeSession(), newMemoryState()
	provider := &autoNextProvider{
		episodes: []int{1, 2}, blockFirst: make(chan struct{}),
		started: make(chan struct{}), canceled: make(chan struct{}),
	}
	service := NewService(&cachingAniList{}, provider, &fakePlayer{session: session}, state, nil, nil, DefaultConfig(), nil)
	defer service.Close()
	startTestPlayback(t, service)
	session.events <- mpv.Event{Type: mpv.EventFileLoaded, EntryID: 1}
	session.events <- mpv.Event{Type: mpv.EventDuration, EntryID: 1, Value: 100}
	session.events <- mpv.Event{Type: mpv.EventPosition, EntryID: 1, Value: 85}
	awaitRace(t, provider.started)

	close(session.events)
	awaitRace(t, session.closedCh)
	awaitRace(t, provider.canceled)
	done := make(chan struct{})
	go func() {
		service.workers.Wait()
		close(done)
	}()
	awaitRace(t, done)
	if progress := state.saved(154587, 1); progress.Position != 85 || progress.Duration != 100 || progress.Complete {
		t.Fatalf("progress after IPC closure = %+v", progress)
	}
}

func TestPlaybackLoadInvalidatesResolvedEpisode(t *testing.T) {
	for _, prepared := range []bool{false, true} {
		for _, failLoad := range []bool{false, true} {
			t.Run(fmt.Sprintf("prepared=%t/failLoad=%t", prepared, failLoad), func(t *testing.T) {
				primary := &invalidatingProvider{stackTestProvider: stackTestProvider{name: "allanime", streamErr: fmt.Errorf("unavailable")}}
				fallback := &invalidatingProvider{stackTestProvider: stackTestProvider{name: "animepahe", streamURL: "https://video.test/expired"}}
				config := DefaultConfig()
				config.Providers = []string{"allanime", "animepahe"}
				config.AutoNext = false
				config.Translation, config.PreferredQuality = "dub", "worst"
				service := NewServiceWithProviders(&cachingAniList{}, map[string]provider.Client{
					"allanime": primary, "animepahe": fallback,
				}, nil, nil, nil, nil, config, nil)
				defer service.Close()
				session := newFakeSession()
				if failLoad {
					session.loadErr = fmt.Errorf("load failed")
				}
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				original := Episode{MediaID: 154587, Number: 1, Provider: "allanime", ProviderID: "original-show", Value: "original-value"}
				active := &activePlayback{ctx: ctx, cancel: cancel, session: session, episodes: []Episode{original}, index: 0}
				if prepared {
					stream, resolved, err := service.resolveStream(ctx, original)
					if err != nil {
						t.Fatal(err)
					}
					active.nextReady = &nextResult{episode: resolved, stream: stream}
					service.loadPreparedNext(active)
				} else {
					service.navigate(active, 0, false)
				}
				if failLoad {
					if active.episodes[active.index] != original {
						t.Fatal("failed Load changed active episode")
					}
				} else {
					if len(fallback.invalidations) != 0 {
						t.Fatal("successful Load invalidated streams")
					}
					service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventStartFile, EntryID: 2})
					service.handlePlaybackEvent(active, mpv.Event{Type: mpv.EventEndFile, EntryID: 2, Reason: "error"})
				}
				want := invalidationCall{provider.Episode{ShowID: "animepahe-show", Number: 1, Value: "animepahe-episode"}, "dub", "worst"}
				if len(primary.invalidations) != 0 || len(fallback.invalidations) != 1 || fallback.invalidations[0] != want {
					t.Fatalf("invalidations: primary=%v fallback=%v, want %v", primary.invalidations, fallback.invalidations, want)
				}
				if session.loadCount() != 1 {
					t.Fatalf("Load calls = %d, want 1 (no retry)", session.loadCount())
				}
			})
		}
	}
}

func startTestPlayback(t *testing.T, service *Service) {
	t.Helper()
	if _, err := service.Search(t.Context(), "frieren"); err != nil {
		t.Fatal(err)
	}
	episodes, err := service.Episodes(t.Context(), 154587)
	if err != nil {
		t.Fatal(err)
	}
	if err := service.PlayEpisode(t.Context(), episodes[0]); err != nil {
		t.Fatal(err)
	}
}

func waitFor(t *testing.T, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(time.Second)
	for !condition() {
		if time.Now().After(deadline) {
			t.Fatal("timed out waiting for condition")
		}
		time.Sleep(time.Millisecond)
	}
}
