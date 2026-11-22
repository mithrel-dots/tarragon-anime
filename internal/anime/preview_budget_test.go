package anime

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"

	"tarragon-anime/internal/anilist"
	"tarragon-anime/internal/preview"
	"tarragon-anime/internal/store"
)

type coverTransport func(*http.Request) (*http.Response, error)

func (f coverTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	return f(req)
}

func TestMediaBatchesSharePreviewBudget(t *testing.T) {
	for _, operation := range []string{"search", "list", "history sync"} {
		t.Run(operation, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				const count = 20
				const remoteCover = "https://image.test/cover.jpg"
				dir := t.TempDir()
				cachedPaths := map[int]string{
					count - 1: filepath.Join(dir, "19.jpg"),
					count:     filepath.Join(dir, "20.jpg"),
				}
				for _, path := range cachedPaths {
					if err := os.WriteFile(path, []byte("cached cover"), 0o600); err != nil {
						t.Fatal(err)
					}
				}
				var summaries []anilist.Media
				var listItems []anilist.ListItem
				for id := 1; id <= count; id++ {
					item := anilist.Media{ID: id, Title: "Slime", AiredEpisodes: -1, CoverURL: remoteCover}
					if id == count {
						item.CoverURL = ""
					}
					summaries = append(summaries, item)
					listItems = append(listItems, anilist.ListItem{Media: item, Progress: 1})
				}
				state, err := store.Open(filepath.Join(dir, "anime.db"))
				if err != nil {
					t.Fatal(err)
				}
				defer state.Close()
				requests := 0
				covers := preview.NewCache(&http.Client{Transport: coverTransport(func(req *http.Request) (*http.Response, error) {
					requests++
					<-req.Context().Done()
					return nil, req.Context().Err()
				})}, dir)
				client := summaryAniList{&cachingAniList{}, summaries}
				service := NewService(client, nil, nil, state, covers, &fakeSync{listItems: listItems}, DefaultConfig(), nil)
				defer service.Close()

				start := time.Now()
				switch operation {
				case "search":
					items, err := service.Search(t.Context(), "slime")
					if err != nil || len(items) != count {
						t.Fatalf("Search() = %d results, %v; want %d", len(items), err, count)
					}
				case "list":
					items, err := service.List(t.Context(), "CURRENT")
					if err != nil || len(items) != count {
						t.Fatalf("List() = %d results, %v; want %d", len(items), err, count)
					}
				case "history sync":
					service.PullSync(t.Context())
				}
				if elapsed := time.Since(start); elapsed != previewBudget || requests != 1 {
					t.Fatalf("elapsed=%s requests=%d, want %s and one request", elapsed, requests, previewBudget)
				}
				for _, item := range summaries {
					want := item.CoverURL
					if path, found := cachedPaths[item.ID]; found {
						want = path
					}
					cached, found, err := state.CachedMedia(t.Context(), item.ID)
					if err != nil || !found || cached.PreviewPath != want {
						t.Fatalf("cached media %d = %+v, found=%v, err=%v; want preview %q", item.ID, cached, found, err, want)
					}
				}
				if operation == "history sync" {
					progress, found, err := state.MediaProgress(t.Context(), count)
					if err != nil || !found || !progress.Complete {
						t.Fatalf("last imported progress = %+v, found=%v, err=%v", progress, found, err)
					}
				}
			})
		})
	}
}

func TestSearchCancelsStalledPreviewWithCaller(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		requests := 0
		covers := preview.NewCache(&http.Client{Transport: coverTransport(func(req *http.Request) (*http.Response, error) {
			requests++
			cancel()
			<-req.Context().Done()
			return nil, req.Context().Err()
		})}, t.TempDir())
		items := []anilist.Media{
			{ID: 1, Title: "Slime", CoverURL: "https://image.test/1.jpg"},
			{ID: 2, Title: "Slime", CoverURL: "https://image.test/2.jpg"},
		}
		state := newMemoryState()
		service := NewService(summaryAniList{&cachingAniList{}, items}, nil, nil, state, covers, nil, DefaultConfig(), nil)
		defer service.Close()
		start := time.Now()
		if _, err := service.Search(ctx, "slime"); !errors.Is(err, context.Canceled) {
			t.Fatalf("Search() error = %v, want context.Canceled", err)
		}
		cached, err := state.SearchMedia(t.Context(), "slime")
		if elapsed := time.Since(start); err != nil || len(cached) != 0 || elapsed != 0 || requests != 1 {
			t.Fatalf("cached=%d, err=%v, elapsed=%s, requests=%d; want no writes or delay and one request", len(cached), err, elapsed, requests)
		}
	})
}
