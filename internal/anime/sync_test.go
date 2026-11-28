package anime

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/store"
)

const testCredential = "test-credential"

type fakeSync struct {
	mu           sync.Mutex
	remote       int
	found        bool
	fail         error
	saved        []int
	status       string
	remoteStatus string
	listItems    []anilist.ListItem
	listStatuses []string
}

func (f *fakeSync) Pin() (anilist.Authenticated, string, error) {
	return f, testCredential, nil
}

func (f *fakeSync) ListEntry(context.Context, int) (anilist.ListEntry, bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return anilist.ListEntry{}, false, f.fail
	}
	status := f.remoteStatus
	if status == "" {
		status = "CURRENT"
	}
	return anilist.ListEntry{Progress: f.remote, Status: status}, f.found, nil
}

func (f *fakeSync) SaveProgress(_ context.Context, _ int, progress int, status string) (anilist.ListEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return anilist.ListEntry{}, f.fail
	}
	f.saved = append(f.saved, progress)
	f.status = status
	return anilist.ListEntry{Progress: progress, Status: status}, nil
}

func (f *fakeSync) List(_ context.Context, _ int, status string) ([]anilist.ListItem, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fail != nil {
		return nil, f.fail
	}
	f.listStatuses = append(f.listStatuses, status)
	if f.listItems != nil {
		return append([]anilist.ListItem(nil), f.listItems...), nil
	}
	return []anilist.ListItem{{Media: anilist.Media{ID: 154587, Title: "Frieren", Episodes: 28}, Status: "CURRENT", Progress: 4}}, nil
}

func (f *fakeSync) SetStatus(context.Context, int, string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.fail
}

func (f *fakeSync) Viewer(context.Context) (anilist.Viewer, error) {
	return anilist.Viewer{ID: 1, Name: "mithrel"}, nil
}

func (f *fakeSync) savedProgress() []int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]int(nil), f.saved...)
}

func newSyncService(t *testing.T, state stateStore, syncer syncClient, config Config) *Service {
	t.Helper()
	return NewService(&cachingAniList{}, navigationProvider{}, &fakePlayer{session: newFakeSession()}, state, nil, syncer, config, nil)
}

func TestFlushSyncConflictPolicies(t *testing.T) {
	tests := []struct {
		name     string
		conflict string
		remote   int
		found    bool
		want     []int
	}{
		{name: "highest keeps remote lead", conflict: "highest", remote: 9, found: true, want: nil},
		{name: "highest pushes local lead", conflict: "highest", remote: 1, found: true, want: []int{4}},
		{name: "local overwrites remote", conflict: "local", remote: 9, found: true, want: []int{4}},
		{name: "remote wins", conflict: "remote", remote: 9, found: true, want: nil},
		{name: "remote keeps lower progress", conflict: "remote", remote: 1, found: true, want: nil},
		{name: "no remote entry", conflict: "highest", found: false, want: []int{4}},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := newMemoryState()
			if err := state.EnqueueSync(t.Context(), testCredential, 154587, 4); err != nil {
				t.Fatal(err)
			}
			syncer := &fakeSync{remote: test.remote, found: test.found}
			config := DefaultConfig()
			config.Sync.Conflict = test.conflict
			newSyncService(t, state, syncer, config).FlushSync(t.Context())

			if got := syncer.savedProgress(); len(got) != len(test.want) {
				t.Fatalf("saved = %v, want %v", got, test.want)
			} else if len(got) == 1 && got[0] != test.want[0] {
				t.Fatalf("saved = %v, want %v", got, test.want)
			}
			if state.pendingCount() != 0 {
				t.Fatalf("queue not drained: %d", state.pendingCount())
			}
		})
	}
}

func TestPullSyncImportsAniListHistory(t *testing.T) {
	state := newMemoryState()
	syncer := &fakeSync{listItems: []anilist.ListItem{
		{Media: anilist.Media{ID: 154587, Title: "Frieren", Episodes: 28}, Status: "CURRENT", Progress: 4},
		{Media: anilist.Media{ID: 1, Title: "Planning"}, Status: "PLANNING", Progress: 0},
	}}
	service := newSyncService(t, state, syncer, DefaultConfig())
	defer service.Close()
	changes, stop := service.WatchChanges()
	defer stop()
	service.PullSync(t.Context())
	awaitChange(t, changes)

	progress := state.saved(154587, 4)
	if !progress.Complete {
		t.Fatalf("progress = %#v, want completed episode 4", progress)
	}
	if media := state.media[154587]; media.Title != "Frieren" || media.Episodes != 28 {
		t.Fatalf("media = %#v", media)
	}
	if _, found, _ := state.MediaProgress(t.Context(), 1); found {
		t.Fatal("zero-progress planning entry was imported")
	}
	if len(syncer.listStatuses) != 1 || syncer.listStatuses[0] != "" {
		t.Fatalf("list statuses = %v, want an unfiltered history query", syncer.listStatuses)
	}
}

func TestPullSyncConflictPolicies(t *testing.T) {
	tests := []struct {
		name       string
		conflict   string
		local      int
		remote     int
		wantImport bool
	}{
		{name: "highest imports remote lead", conflict: "highest", local: 4, remote: 6, wantImport: true},
		{name: "highest keeps local lead", conflict: "highest", local: 4, remote: 2},
		{name: "local keeps local history", conflict: "local", local: 4, remote: 6},
		{name: "remote imports remote rollback", conflict: "remote", local: 4, remote: 2, wantImport: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := newMemoryState()
			if err := state.SaveProgress(t.Context(), store.Progress{MediaID: 154587, Episode: test.local, Complete: true}); err != nil {
				t.Fatal(err)
			}
			syncer := &fakeSync{listItems: []anilist.ListItem{{
				Media: anilist.Media{ID: 154587, Title: "Frieren", Episodes: 28}, Progress: test.remote,
			}}}
			config := DefaultConfig()
			config.Sync.Conflict = test.conflict
			newSyncService(t, state, syncer, config).PullSync(t.Context())

			_, imported, err := state.Progress(t.Context(), 154587, test.remote)
			if err != nil {
				t.Fatal(err)
			}
			if imported != test.wantImport {
				t.Fatalf("remote episode imported = %v, want %v", imported, test.wantImport)
			}
		})
	}
}

func TestFlushSyncKeepsQueueWhenOffline(t *testing.T) {
	state := newMemoryState()
	if err := state.EnqueueSync(t.Context(), testCredential, 154587, 4); err != nil {
		t.Fatal(err)
	}
	syncer := &fakeSync{fail: errors.New("network unreachable")}
	newSyncService(t, state, syncer, DefaultConfig()).FlushSync(t.Context())
	if state.pendingCount() != 1 {
		t.Fatalf("queue length = %d, want 1", state.pendingCount())
	}
	if len(state.failures) != 1 {
		t.Fatalf("failures = %v", state.failures)
	}

	syncer.mu.Lock()
	syncer.fail = nil
	syncer.mu.Unlock()
	newSyncService(t, state, syncer, DefaultConfig()).FlushSync(t.Context())
	if state.pendingCount() != 0 || len(syncer.savedProgress()) != 1 {
		t.Fatalf("retry failed: queue=%d saved=%v", state.pendingCount(), syncer.savedProgress())
	}
}

func TestSyncKeepsOfflineIntentWithItsCredentialAcrossRestart(t *testing.T) {
	currentToken := "first-token"
	offline := true
	viewerResponse := `null`
	var headers []string
	var progress []int
	httpClient := &http.Client{Transport: raceHTTPTransport(func(r *http.Request) (*http.Response, error) {
		var request struct {
			Query     string
			Variables struct{ Progress int }
		}
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			return nil, err
		}
		headers = append(headers, r.Header.Get("Authorization"))
		if offline {
			return nil, errors.New("network unreachable")
		}
		var data string
		switch {
		case strings.Contains(request.Query, "Viewer"):
			data = `{"Viewer":` + viewerResponse + `}`
			if strings.Contains(viewerResponse, `"id":1`) {
				currentToken = "second-token"
			}
		case strings.Contains(request.Query, "mediaListEntry"):
			currentToken = "third-token"
			data = `{"Media":{"mediaListEntry":null}}`
		default:
			progress = append(progress, request.Variables.Progress)
			data = `{"SaveMediaListEntry":{"id":9,"progress":4,"status":"CURRENT"}}`
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":` + data + `}`))}, nil
	})}
	source := func() (string, error) { return currentToken, nil }
	path := filepath.Join(t.TempDir(), "anime.db")
	state, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	syncer := anilist.NewAuthenticatedClient(httpClient, source)
	_, credential, err := syncer.Pin()
	if err != nil || credential == "" || credential == currentToken {
		t.Fatalf("Pin() did not produce a credential fingerprint: %v", err)
	}
	service := newSyncService(t, state, syncer, DefaultConfig())
	active := &activePlayback{ctx: service.rootCtx, episodes: []Episode{{MediaID: 154587, Number: 4}}}
	service.queueSync(active)
	service.Close()
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	state, err = store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	service = newSyncService(t, state, anilist.NewAuthenticatedClient(httpClient, source), DefaultConfig())
	defer service.Close()

	headers = nil
	currentToken = "second-token"
	offline = false
	viewerResponse = `{"id":2,"name":"second"}`
	service.FlushSync(t.Context())
	if !slices.Equal(headers, []string{"Bearer second-token"}) || len(progress) != 0 {
		t.Fatalf("another account attempted sync for the offline intent: %v", headers)
	}
	headers = nil
	currentToken = "first-token"
	offline = true
	service.FlushSync(t.Context())
	if !slices.Equal(headers, []string{"Bearer first-token"}) || len(progress) != 0 {
		t.Fatalf("offline retry: headers=%v progress=%v", headers, progress)
	}
	offline = false
	viewerResponse = `null`
	headers = nil
	service.FlushSync(t.Context())
	if !slices.Equal(headers, []string{"Bearer first-token"}) || len(progress) != 0 {
		t.Fatalf("unverified viewer attempted progress sync: headers=%v progress=%v", headers, progress)
	}
	headers = nil
	viewerResponse = `{"id":1,"name":"first"}`
	service.FlushSync(t.Context())
	if !slices.Equal(headers, []string{"Bearer first-token", "Bearer first-token", "Bearer first-token"}) || !slices.Equal(progress, []int{4}) {
		t.Fatalf("credential changed between Viewer, read, and write: headers=%v progress=%v", headers, progress)
	}
	items, err := state.PendingSyncs(t.Context(), credential, 1, 10, true)
	if err != nil || len(items) != 0 {
		t.Fatalf("pending after successful retry = %v, %v", items, err)
	}
}

func TestSyncRetriesUntilAniListConfirmsProgress(t *testing.T) {
	ctx := t.Context()
	path := filepath.Join(t.TempDir(), "anime.db")
	responses := []string{
		`{"SaveMediaListEntry":null}`,
		`{}`,
		`{"SaveMediaListEntry":{"status":"CURRENT","progress":4}}`,
		`{"SaveMediaListEntry":{"id":9,"status":"CURRENT"}}`,
		`{"SaveMediaListEntry":{"id":9,"status":"CURRENT","progress":2}}`,
		`{"SaveMediaListEntry":{"id":9,"status":"COMPLETED","progress":4}}`,
		`{"SaveMediaListEntry":{"id":9,"status":"CURRENT","progress":4}}`,
	}
	for i, mutationResponse := range responses {
		state := openSyncState(t, path)
		httpClient := &http.Client{Transport: raceHTTPTransport(func(r *http.Request) (*http.Response, error) {
			var request struct{ Query string }
			if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
				return nil, err
			}
			data := mutationResponse
			switch {
			case strings.Contains(request.Query, "Viewer"):
				data = `{"Viewer":{"id":1,"name":"first"}}`
			case strings.Contains(request.Query, "mediaListEntry"):
				data = `{"Media":{"mediaListEntry":null}}`
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"data":` + data + `}`))}, nil
		})}
		client := anilist.NewAuthenticatedClient(httpClient, func() (string, error) { return "first-token", nil })
		_, credential, err := client.Pin()
		if err != nil {
			t.Fatal(err)
		}
		if i == 0 {
			if err := state.EnqueueSync(ctx, credential, 154587, 4); err != nil {
				t.Fatal(err)
			}
		}
		service := newSyncService(t, state, client, DefaultConfig())
		service.FlushSync(ctx)
		service.Close()
		items, err := state.PendingSyncs(ctx, credential, 1, 10, true)
		if err != nil {
			t.Fatal(err)
		}
		if i == len(responses)-1 {
			if len(items) != 0 {
				t.Fatalf("confirmed mutation left pending items: %#v", items)
			}
		} else if len(items) != 1 || items[0].Episode != 4 || items[0].Attempts != i+1 {
			t.Fatalf("response %s changed the pending intent: %#v", mutationResponse, items)
		}
		if err := state.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

type scriptedSync struct {
	*fakeSync
	credential string
	viewerErr  error
	read       func(context.Context) (anilist.ListEntry, bool, error)
	write      func(int) error
}

func (s *scriptedSync) Pin() (anilist.Authenticated, string, error) {
	return s, s.credential, nil
}

func (s *scriptedSync) Viewer(ctx context.Context) (anilist.Viewer, error) {
	if s.viewerErr != nil {
		return anilist.Viewer{}, s.viewerErr
	}
	return s.fakeSync.Viewer(ctx)
}

func (s *scriptedSync) ListEntry(ctx context.Context, _ int) (anilist.ListEntry, bool, error) {
	return s.read(ctx)
}

func (s *scriptedSync) SaveProgress(_ context.Context, _ int, progress int, status string) (anilist.ListEntry, error) {
	return anilist.ListEntry{Progress: progress, Status: status}, s.write(progress)
}

func openSyncState(t *testing.T, path string) *store.Store {
	t.Helper()
	state, err := store.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = state.Close() })
	return state
}

func TestSyncOrdersSameViewerAcrossCredentialsAndRestart(t *testing.T) {
	tests := []struct {
		name              string
		conflict          string
		firstVerified     bool
		secondEpisode     int
		remoteAfterSecond int
		want              []int
		wantReads         int
	}{
		{name: "local drops unverified older intent", conflict: "local", secondEpisode: 7, want: []int{7}, wantReads: 1},
		{name: "local drops verified older intent", conflict: "local", firstVerified: true, secondEpisode: 7, want: []int{7}, wantReads: 1},
		{name: "highest pushes late verified peak", conflict: "highest", secondEpisode: 3, want: []int{3, 8}, wantReads: 2},
		{name: "highest keeps remote lead over late verified peak", conflict: "highest", secondEpisode: 3, remoteAfterSecond: 10, want: []int{3}, wantReads: 2},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ctx := t.Context()
			path := filepath.Join(t.TempDir(), "anime.db")
			firstState := openSyncState(t, path)
			secondState := openSyncState(t, path)
			config := DefaultConfig()
			config.Sync.Conflict = test.conflict
			var progress []int
			var reads int
			remote := 0
			read := func(context.Context) (anilist.ListEntry, bool, error) {
				reads++
				return anilist.ListEntry{Progress: remote}, remote > 0, nil
			}
			write := func(episode int) error {
				progress = append(progress, episode)
				remote = episode
				return nil
			}
			offline := errors.New("network unreachable")
			first := &scriptedSync{fakeSync: &fakeSync{}, credential: "first", write: write}
			if test.firstVerified {
				first.read = func(context.Context) (anilist.ListEntry, bool, error) {
					return anilist.ListEntry{}, false, offline
				}
			} else {
				first.viewerErr = offline
			}
			second := &scriptedSync{fakeSync: &fakeSync{}, credential: "second", read: read, write: write}
			service := newSyncService(t, firstState, first, config)
			if err := firstState.EnqueueSync(ctx, first.credential, 154587, 8); err != nil {
				t.Fatal(err)
			}
			service.FlushSync(ctx)
			service.Close()
			if err := secondState.EnqueueSync(ctx, second.credential, 154587, test.secondEpisode); err != nil {
				t.Fatal(err)
			}
			service = newSyncService(t, secondState, second, config)
			service.FlushSync(ctx)
			service.Close()
			if !slices.Equal(progress, []int{test.secondEpisode}) {
				t.Fatalf("second credential wrote %v; want only episode %d", progress, test.secondEpisode)
			}
			if test.remoteAfterSecond > 0 {
				remote = test.remoteAfterSecond
			}
			for _, state := range []*store.Store{firstState, secondState} {
				if err := state.Close(); err != nil {
					t.Fatal(err)
				}
			}

			first.viewerErr = nil
			first.read = read
			reopened := openSyncState(t, path)
			service = newSyncService(t, reopened, first, config)
			defer service.Close()
			service.FlushSync(ctx)
			if !slices.Equal(progress, test.want) || reads != test.wantReads {
				t.Fatalf("after rotation: progress=%v reads=%d; want %v and %d reads", progress, reads, test.want, test.wantReads)
			}
			if err := reopened.EnqueueSync(ctx, first.credential, 154587, 2); err != nil {
				t.Fatal(err)
			}
			service.FlushSync(ctx)
			want := test.want
			if test.conflict == "local" {
				want = append(slices.Clone(want), 2)
			}
			if !slices.Equal(progress, want) {
				t.Fatalf("after latest decrease: progress=%v; want %v", progress, want)
			}
		})
	}
}

func TestHighestSyncPreservesOfflinePeakAfterRewatch(t *testing.T) {
	state := openSyncState(t, filepath.Join(t.TempDir(), "anime.db"))
	syncer := &fakeSync{fail: errors.New("network unreachable")}
	service := newSyncService(t, state, syncer, DefaultConfig())
	defer service.Close()
	ctx := t.Context()
	const mediaID = 154587
	if err := state.EnqueueSync(ctx, testCredential, mediaID, 8); err != nil {
		t.Fatal(err)
	}
	service.FlushSync(ctx)
	if err := state.EnqueueSync(ctx, testCredential, mediaID, 3); err != nil {
		t.Fatal(err)
	}
	watched := store.Progress{MediaID: mediaID, Episode: 3, Position: 37}
	if err := state.SaveProgress(ctx, watched); err != nil {
		t.Fatal(err)
	}
	syncer.fail = nil
	service.FlushSync(ctx)
	if got := syncer.savedProgress(); !slices.Equal(got, []int{8}) {
		t.Fatalf("synced progress after rewatch = %v, want episode 8", got)
	}
	if got, found, err := state.MediaProgress(ctx, mediaID); err != nil || !found || got != watched {
		t.Fatalf("local progress = %#v, %v, %v; want %#v", got, found, err, watched)
	}
}

func TestSyncSerializesDrainAcrossIndependentStores(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	firstState, secondState := openSyncState(t, path), openSyncState(t, path)
	ctx := t.Context()
	const mediaID = 154587
	oldRead := make(chan struct{})
	release := make(chan struct{})
	var releaseOnce sync.Once
	defer releaseOnce.Do(func() { close(release) })
	var mu sync.Mutex
	var writes []int
	remote := 0
	read := func(context.Context) (anilist.ListEntry, bool, error) {
		mu.Lock()
		defer mu.Unlock()
		return anilist.ListEntry{Progress: remote}, remote > 0, nil
	}
	write := func(episode int) error {
		mu.Lock()
		defer mu.Unlock()
		writes = append(writes, episode)
		remote = episode
		return nil
	}
	first := &scriptedSync{
		fakeSync:   &fakeSync{},
		credential: testCredential,
		read: func(ctx context.Context) (anilist.ListEntry, bool, error) {
			entry, found, err := read(ctx)
			close(oldRead)
			<-release
			return entry, found, err
		},
		write: write,
	}
	second := &scriptedSync{fakeSync: &fakeSync{}, credential: testCredential, read: read, write: write}
	older := newSyncService(t, firstState, first, DefaultConfig())
	newer := newSyncService(t, secondState, second, DefaultConfig())
	defer older.Close()
	defer newer.Close()
	if err := firstState.EnqueueSync(ctx, testCredential, mediaID, 4); err != nil {
		t.Fatal(err)
	}
	flushed := make(chan struct{})
	go func() {
		defer close(flushed)
		older.FlushSync(ctx)
	}()
	select {
	case <-oldRead:
	case <-time.After(time.Second):
		t.Fatal("older drain did not reach the remote read")
	}

	writeCtx, cancelWrite := context.WithTimeout(ctx, time.Second)
	defer cancelWrite()
	watched := store.Progress{MediaID: mediaID, Episode: 7, Position: 31}
	if err := secondState.SaveProgress(writeCtx, watched); err != nil {
		t.Fatalf("playback progress blocked by network drain: %v", err)
	}
	if err := secondState.EnqueueSync(writeCtx, testCredential, mediaID, 7); err != nil {
		t.Fatal(err)
	}
	waitCtx, cancelWait := context.WithTimeout(ctx, 75*time.Millisecond)
	defer cancelWait()
	newer.FlushSync(waitCtx)
	if waitCtx.Err() != context.DeadlineExceeded {
		t.Fatal("second store did not wait for the in-flight drain")
	}
	releaseOnce.Do(func() { close(release) })
	select {
	case <-flushed:
	case <-time.After(time.Second):
		t.Fatal("older drain failed to release its lock")
	}
	newer.FlushSync(ctx)
	if !slices.Equal(writes, []int{4, 7}) {
		t.Fatalf("remote writes = %v; want [4 7]", writes)
	}
	if got, found, err := secondState.MediaProgress(ctx, mediaID); err != nil || !found || got != watched {
		t.Fatalf("local progress = %#v, %v, %v; want %#v", got, found, err, watched)
	}
}

func TestSyncMarksCompletedOnFinalEpisode(t *testing.T) {
	state := newMemoryState()
	if err := state.EnqueueSync(t.Context(), testCredential, 154587, 28); err != nil {
		t.Fatal(err)
	}
	syncer := &fakeSync{}
	newSyncService(t, state, syncer, DefaultConfig()).FlushSync(t.Context())
	if syncer.status != "COMPLETED" {
		t.Fatalf("status = %q, want COMPLETED", syncer.status)
	}
}

func TestSyncCompletesEqualFinalProgress(t *testing.T) {
	state := newMemoryState()
	if err := state.EnqueueSync(t.Context(), testCredential, 154587, 28); err != nil {
		t.Fatal(err)
	}
	syncer := &fakeSync{remote: 28, found: true, remoteStatus: "CURRENT"}
	newSyncService(t, state, syncer, DefaultConfig()).FlushSync(t.Context())
	if got := syncer.savedProgress(); len(got) != 1 || got[0] != 28 || syncer.status != "COMPLETED" {
		t.Fatalf("saved = %v status = %q, want final COMPLETED update", got, syncer.status)
	}
}

type flakyMetadataAniList struct {
	err error
}

func (c *flakyMetadataAniList) Search(context.Context, string) ([]anilist.Media, error) {
	return nil, nil
}

func (c *flakyMetadataAniList) Get(context.Context, int) (anilist.Media, error) {
	if c.err != nil {
		return anilist.Media{}, c.err
	}
	return anilist.Media{ID: 154587, Episodes: 28}, nil
}

func TestSyncKeepsEqualProgressQueuedWhenFinalStatusLookupFails(t *testing.T) {
	state := newMemoryState()
	if err := state.EnqueueSync(t.Context(), testCredential, 154587, 28); err != nil {
		t.Fatal(err)
	}
	metadata := &flakyMetadataAniList{err: errors.New("metadata unavailable")}
	syncer := &fakeSync{remote: 28, found: true, remoteStatus: "CURRENT"}
	service := NewService(metadata, navigationProvider{}, &fakePlayer{session: newFakeSession()}, state, nil, syncer, DefaultConfig(), nil)
	defer service.Close()
	service.FlushSync(t.Context())
	if state.pendingCount() != 1 || len(state.failures) != 1 || len(syncer.savedProgress()) != 0 {
		t.Fatalf("failed lookup queue=%d failures=%v saved=%v", state.pendingCount(), state.failures, syncer.savedProgress())
	}

	metadata.err = nil
	service.FlushSync(t.Context())
	if state.pendingCount() != 0 || len(syncer.savedProgress()) != 1 || syncer.status != "COMPLETED" {
		t.Fatalf("retry queue=%d saved=%v status=%q", state.pendingCount(), syncer.savedProgress(), syncer.status)
	}
}

func TestQueueSyncMarksPlaybackOnlyAfterEnqueueSucceeds(t *testing.T) {
	state := newMemoryState()
	state.enqueue = errors.New("disk full")
	service := newSyncService(t, state, &fakeSync{}, DefaultConfig())
	defer service.Close()
	active := &activePlayback{
		ctx:      service.rootCtx,
		episodes: []Episode{{MediaID: 154587, Number: 4}},
		index:    0,
	}
	service.queueSync(active)
	if active.synced {
		t.Fatal("playback marked synced after enqueue failed")
	}
	state.mu.Lock()
	state.enqueue = nil
	state.mu.Unlock()
	service.queueSync(active)
	if !active.synced {
		t.Fatal("playback not marked synced after enqueue succeeded")
	}
}

type blockingSync struct {
	*fakeSync
	started chan struct{}
	finish  chan struct{}
}

func (s *blockingSync) Pin() (anilist.Authenticated, string, error) {
	return s, testCredential, nil
}

func (s *blockingSync) ListEntry(ctx context.Context, _ int) (anilist.ListEntry, bool, error) {
	close(s.started)
	<-ctx.Done()
	<-s.finish
	return anilist.ListEntry{}, false, ctx.Err()
}

func TestCloseCancelsAndWaitsForImmediateSync(t *testing.T) {
	state := newMemoryState()
	syncer := &blockingSync{
		fakeSync: &fakeSync{},
		started:  make(chan struct{}),
		finish:   make(chan struct{}),
	}
	service := newSyncService(t, state, syncer, DefaultConfig())
	active := &activePlayback{
		ctx:      service.rootCtx,
		episodes: []Episode{{MediaID: 154587, Number: 4}},
		index:    0,
	}
	service.queueSync(active)
	select {
	case <-syncer.started:
	case <-time.After(time.Second):
		t.Fatal("immediate sync did not start")
	}

	closed := make(chan struct{})
	go func() {
		service.Close()
		close(closed)
	}()
	select {
	case <-service.rootCtx.Done():
	case <-time.After(time.Second):
		t.Fatal("Close did not cancel immediate sync")
	}
	select {
	case <-closed:
		t.Fatal("Close returned before immediate sync exited")
	default:
	}
	close(syncer.finish)
	select {
	case <-closed:
	case <-time.After(time.Second):
		t.Fatal("Close did not return after immediate sync exited")
	}
}

func TestSyncDisabledWithoutToken(t *testing.T) {
	state := newMemoryState()
	if err := state.EnqueueSync(t.Context(), testCredential, 1, 1); err != nil {
		t.Fatal(err)
	}
	syncer := anilist.NewAuthenticatedClient(nil, func() (string, error) { return "", nil })
	newSyncService(t, state, syncer, DefaultConfig()).FlushSync(t.Context())
	if state.pendingCount() != 1 {
		t.Fatal("queue drained without an AniList token")
	}
}

func TestContinueWatchingAdvancesAfterCompletedEpisode(t *testing.T) {
	state := newMemoryState()
	if err := state.SaveMedia(t.Context(), store.MediaInfo{ID: 154587, Title: "Frieren", Episodes: 28}); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveProgress(t.Context(), store.Progress{MediaID: 154587, Episode: 4, Complete: true}); err != nil {
		t.Fatal(err)
	}
	entries, err := newSyncService(t, state, nil, DefaultConfig()).ContinueWatching(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Episode != 5 || entries[0].Continues {
		t.Fatalf("ContinueWatching() = %#v", entries)
	}
}
