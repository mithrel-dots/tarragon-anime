package anime

import (
	"context"
	"errors"
	"slices"
	"testing"
	"testing/synctest"
	"time"

	"tarragon-anime/internal/mpv"
	"tarragon-anime/internal/store"
	"tarragon-anime/internal/streamlog"
)

func TestPlaybackActionProgress(t *testing.T) {
	for _, action := range []string{"play", "play episode", "resume"} {
		t.Run(action, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				session := newFakeSession()
				service := NewService(&cachingAniList{}, navigationProvider{}, &fakePlayer{session: session}, nil, nil, nil, DefaultConfig(), nil)
				defer service.Close()

				var stages []string
				ctx := streamlog.WithActionProgress(t.Context(), func(stage string) { stages = append(stages, stage) })
				const mediaID = 154587
				var err error
				switch action {
				case "play":
					err = service.Play(ctx, mediaID, 1, "")
				case "play episode":
					err = service.PlayEpisode(ctx, Episode{MediaID: mediaID, Number: 1})
				case "resume":
					err = service.ResumeMedia(ctx, mediaID, "")
				}
				if err != nil {
					t.Fatal(err)
				}
				// Navigation happens after the action has returned.
				session.events <- mpv.Event{Type: mpv.EventNext}
				synctest.Wait()
				want := []string{"Finding episode…", "Resolving stream…", "Starting mpv…"}
				if !slices.Equal(stages, want) {
					t.Fatalf("progress = %q, want %q", stages, want)
				}
				if session.loadCount() != 1 {
					t.Fatal("navigation did not load the next episode")
				}
			})
		})
	}
}

type changeTestState struct {
	*memoryState
	saveErr error
}

func (s *changeTestState) SaveProgress(ctx context.Context, progress store.Progress) error {
	if s.saveErr != nil {
		return s.saveErr
	}
	return s.memoryState.SaveProgress(ctx, progress)
}

func TestWatchChangesBroadcastsOnlySavedHistory(t *testing.T) {
	state := &changeTestState{memoryState: newMemoryState(), saveErr: errors.New("save failed")}
	service := NewService(nil, nil, nil, state, nil, nil, DefaultConfig(), nil)
	defer service.Close()
	first, stopFirst := service.WatchChanges()
	second, stopSecond := service.WatchChanges()
	defer stopSecond()

	active := &activePlayback{ctx: t.Context(), episodes: []Episode{{MediaID: 1, Number: 1}}, position: 12}
	service.saveProgress(active, false) // No position recorded by mpv yet.
	active.hasProgress = true
	service.saveProgress(active, false) // Save failed.
	assertNoChange(t, first)
	assertNoChange(t, second)

	state.saveErr = nil
	service.saveProgress(active, false)
	active.position = 16
	service.saveProgress(active, false)
	for _, changes := range []<-chan struct{}{first, second} {
		awaitChange(t, changes)
		if got := state.saved(1, 1).Position; got != 16 {
			t.Fatalf("saved position = %v, want 16", got)
		}
		assertNoChange(t, changes)
	}

	stopFirst()
	stopFirst()
	if _, open := <-first; open {
		t.Fatal("unsubscribed channel is still open")
	}
	service.saveProgress(active, true)
	awaitChange(t, second)
	service.Close()
	if _, open := <-second; open {
		t.Fatal("subscriber left open after service close")
	}
}

func assertNoChange(t *testing.T, changes <-chan struct{}) {
	t.Helper()
	select {
	case <-changes:
		t.Fatal("unexpected change")
	default:
	}
}

func awaitChange(t *testing.T, changes <-chan struct{}) {
	t.Helper()
	select {
	case _, open := <-changes:
		if !open {
			t.Fatal("subscription closed")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("missing change notification")
	}
}
