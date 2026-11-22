package store

import (
	"database/sql"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func TestStorePersistsMappingsAndProgress(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "anime.db")
	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SaveProviderMapping(t.Context(), 154587, "allanime", "show-1"); err != nil {
		t.Fatal(err)
	}
	wantProgress := Progress{MediaID: 154587, Episode: 4, Position: 317.5, Duration: 1440, Complete: false}
	if err := state.SaveProgress(t.Context(), wantProgress); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	state, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	providerID, found, err := state.ProviderMapping(t.Context(), 154587, "allanime")
	if err != nil {
		t.Fatal(err)
	}
	if !found || providerID != "show-1" {
		t.Fatalf("ProviderMapping() = %q, %v", providerID, found)
	}
	progress, found, err := state.Progress(t.Context(), 154587, 4)
	if err != nil {
		t.Fatal(err)
	}
	if !found || progress != wantProgress {
		t.Fatalf("Progress() = %#v, %v, want %#v", progress, found, wantProgress)
	}
}

func TestStoreResumeEntriesAndSyncQueue(t *testing.T) {
	state, err := Open(filepath.Join(t.TempDir(), "anime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if err := state.SaveMedia(t.Context(), MediaInfo{ID: 1, Title: "Frieren", PreviewPath: "/tmp/1.jpg", Episodes: 28}); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveProgress(t.Context(), Progress{MediaID: 1, Episode: 3, Position: 120, Duration: 1400}); err != nil {
		t.Fatal(err)
	}
	if err := state.SaveProgress(t.Context(), Progress{MediaID: 1, Episode: 4, Position: 30, Duration: 1400}); err != nil {
		t.Fatal(err)
	}
	entries, err := state.ResumeEntries(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Episode != 4 || entries[0].Title != "Frieren" || entries[0].TotalEpisodes != 28 {
		t.Fatalf("ResumeEntries() = %#v", entries)
	}
	progress, found, err := state.MediaProgress(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !found || progress.Episode != 4 {
		t.Fatalf("MediaProgress() = %#v, %v", progress, found)
	}

	if err := state.EnqueueSync(t.Context(), "first", 1, 4); err != nil {
		t.Fatal(err)
	}
	if err := state.EnqueueSync(t.Context(), "first", 1, 4); err != nil {
		t.Fatal(err)
	}
	items, err := state.PendingSyncs(t.Context(), "first", 1, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Episode != 4 {
		t.Fatalf("PendingSyncs() = %#v", items)
	}
	if err := state.RecordSyncFailure(t.Context(), items[0].ID, "offline"); err != nil {
		t.Fatal(err)
	}
	items, err = state.PendingSyncs(t.Context(), "first", 1, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 1 || items[0].Attempts != 1 {
		t.Fatalf("PendingSyncs() after failure = %#v", items)
	}
	if err := state.CompleteSync(t.Context(), 1, items[0]); err != nil {
		t.Fatal(err)
	}
	items, err = state.PendingSyncs(t.Context(), "first", 1, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("PendingSyncs() after delete = %#v", items)
	}
}

func TestSyncQueueReplacesIntentByCredentialAndTitle(t *testing.T) {
	state, err := Open(filepath.Join(t.TempDir(), "anime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	ctx := t.Context()
	if err := state.EnqueueSync(ctx, "first", 1, 8); err != nil {
		t.Fatal(err)
	}
	stale, err := state.PendingSyncs(ctx, "first", 1, 10, false)
	if err != nil || len(stale) != 1 {
		t.Fatalf("initial intent = %#v, %v", stale, err)
	}
	if err := state.RecordSyncFailure(ctx, stale[0].ID, "offline"); err != nil {
		t.Fatal(err)
	}
	if err := state.EnqueueSync(ctx, "second", 1, 9); err != nil {
		t.Fatal(err)
	}
	if err := state.EnqueueSync(ctx, "first", 1, 3); err != nil {
		t.Fatal(err)
	}

	if err := state.RecordSyncFailure(ctx, stale[0].ID, "stale failure"); err != nil {
		t.Fatal(err)
	}
	if err := state.CompleteSync(ctx, 1, stale[0]); err != nil {
		t.Fatal(err)
	}
	for _, test := range []struct {
		credential string
		viewer     int
		episode    int
	}{{"first", 1, 3}, {"second", 2, 9}} {
		items, err := state.PendingSyncs(ctx, test.credential, test.viewer, 10, false)
		if err != nil || len(items) != 1 || items[0].Episode != test.episode || items[0].PeakEpisode != test.episode || items[0].Attempts != 0 || items[0].ID == stale[0].ID {
			t.Fatalf("pending for %s = %#v, %v; want fresh intent for episode %d", test.credential, items, err, test.episode)
		}
	}
}

func TestStoreCachedMediaLookup(t *testing.T) {
	for _, tt := range []struct {
		name          string
		airedEpisodes [2]int
	}{
		{name: "unknown_to_airing", airedEpisodes: [2]int{-1, 7}},
		{name: "zero_to_unknown", airedEpisodes: [2]int{0, -1}},
		{name: "airing_to_zero", airedEpisodes: [2]int{7, 0}},
	} {
		t.Run(tt.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "anime.db")
			state, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { state.Close() }()
			for _, airedEpisodes := range tt.airedEpisodes {
				want := MediaInfo{
					ID: 154587, Title: "Frieren", PreviewPath: "/tmp/frieren.jpg",
					Episodes: 28, AiredEpisodes: airedEpisodes,
				}
				if err := state.SaveMedia(t.Context(), want); err != nil {
					t.Fatal(err)
				}
				if err := state.Close(); err != nil {
					t.Fatal(err)
				}
				reopened, err := Open(path)
				if err != nil {
					t.Fatal(err)
				}
				state = reopened

				media, found, err := state.CachedMedia(t.Context(), want.ID)
				if err != nil || !found || media != want {
					t.Fatalf("CachedMedia() = %#v, %v, %v, want %#v", media, found, err, want)
				}
				items, err := state.SearchMedia(t.Context(), "rieren")
				if err != nil || len(items) != 1 || items[0] != want {
					t.Fatalf("SearchMedia() = %#v, %v, want [%#v]", items, err, want)
				}
			}
		})
	}
}

func TestStoreUpdatesProgress(t *testing.T) {
	state, err := Open(filepath.Join(t.TempDir(), "anime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	progress := Progress{MediaID: 1, Episode: 2, Position: 10, Duration: 20}
	if err := state.SaveProgress(t.Context(), progress); err != nil {
		t.Fatal(err)
	}
	progress.Position = 20
	progress.Complete = true
	if err := state.SaveProgress(t.Context(), progress); err != nil {
		t.Fatal(err)
	}
	got, found, err := state.Progress(t.Context(), 1, 2)
	if err != nil {
		t.Fatal(err)
	}
	if !found || got != progress {
		t.Fatalf("Progress() = %#v, %v, want %#v", got, found, progress)
	}
}

func TestProgressRecencyFollowsWrites(t *testing.T) {
	state, err := Open(filepath.Join(t.TempDir(), "anime.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	for _, media := range []MediaInfo{
		{ID: 1, Title: "First"},
		{ID: 2, Title: "Second"},
	} {
		if err := state.SaveMedia(t.Context(), media); err != nil {
			t.Fatal(err)
		}
	}
	for _, progress := range []Progress{
		{MediaID: 1, Episode: 2, Position: 10},
		{MediaID: 1, Episode: 8, Position: 20},
		{MediaID: 2, Episode: 3, Position: 30},
		{MediaID: 1, Episode: 2, Position: 40},
	} {
		if err := state.SaveProgress(t.Context(), progress); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := state.db.ExecContext(t.Context(), `UPDATE watch_progress SET updated_at = 100`); err != nil {
		t.Fatal(err)
	}

	progress, found, err := state.MediaProgress(t.Context(), 1)
	if err != nil {
		t.Fatal(err)
	}
	if !found || progress.Episode != 2 || progress.Position != 40 {
		t.Fatalf("MediaProgress() = %#v, %v, want last-written episode 2", progress, found)
	}
	entries, err := state.ResumeEntries(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 2 || entries[0].MediaID != 1 || entries[0].Episode != 2 || entries[1].MediaID != 2 {
		t.Fatalf("ResumeEntries() = %#v, want media 1 episode 2 followed by media 2", entries)
	}

	var lowerSeq, higherSeq int64
	if err := state.db.QueryRowContext(t.Context(), `
		SELECT lower.write_seq, higher.write_seq
		FROM watch_progress lower, watch_progress higher
		WHERE lower.anilist_id = 1 AND lower.episode = 2
		  AND higher.anilist_id = 1 AND higher.episode = 8`).Scan(&lowerSeq, &higherSeq); err != nil {
		t.Fatal(err)
	}
	if lowerSeq <= higherSeq {
		t.Fatalf("write sequences = lower %d, higher %d; lower episode was written last", lowerSeq, higherSeq)
	}
}

func TestMigrateV1PreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db := createLegacyDatabase(t, path, 1)
	mustExec(t, db, `INSERT INTO provider_mappings VALUES (10, 'allanime', 'show-10', 11)`)
	mustExec(t, db, `INSERT INTO watch_progress VALUES (10, 4, 12.5, 24, 1, 12)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if got := databaseVersion(t, state.db); got != schemaVersion {
		t.Fatalf("user_version = %d, want %d", got, schemaVersion)
	}
	providerID, found, err := state.ProviderMapping(t.Context(), 10, "allanime")
	if err != nil {
		t.Fatal(err)
	}
	if !found || providerID != "show-10" {
		t.Fatalf("ProviderMapping() = %q, %v", providerID, found)
	}
	progress, found, err := state.Progress(t.Context(), 10, 4)
	if err != nil {
		t.Fatal(err)
	}
	want := Progress{MediaID: 10, Episode: 4, Position: 12.5, Duration: 24, Complete: true}
	if !found || progress != want {
		t.Fatalf("Progress() = %#v, %v, want %#v", progress, found, want)
	}
	assertColumnExists(t, state.db, "watch_progress", "write_seq")
	assertTableExists(t, state.db, "media")
	assertTableExists(t, state.db, "sync_queue")
	assertTableExists(t, state.db, "progress_write_sequence")
}

func TestMigrateDeployedV2PreservesData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db := createLegacyDatabase(t, path, 2)
	mustExec(t, db, `INSERT INTO provider_mappings VALUES (20, 'allanime', 'show-20', 100)`)
	mustExec(t, db, `INSERT INTO watch_progress VALUES (20, 2, 5, 25, 0, 100)`)
	mustExec(t, db, `INSERT INTO watch_progress VALUES (20, 7, 15, 25, 1, 200)`)
	mustExec(t, db, `INSERT INTO media VALUES (20, 'Migrated', '/preview.jpg', 12, 300)`)
	mustExec(t, db, `INSERT INTO sync_queue (anilist_id, episode, attempts, last_error, updated_at)
		VALUES (20, 7, 2, 'offline', 400)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if got := databaseVersion(t, state.db); got != schemaVersion {
		t.Fatalf("user_version = %d, want %d", got, schemaVersion)
	}
	progress, found, err := state.MediaProgress(t.Context(), 20)
	if err != nil {
		t.Fatal(err)
	}
	if !found || progress.Episode != 7 || !progress.Complete {
		t.Fatalf("MediaProgress() = %#v, %v", progress, found)
	}
	entries, err := state.ResumeEntries(t.Context(), 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Title != "Migrated" || entries[0].Episode != 7 {
		t.Fatalf("ResumeEntries() = %#v", entries)
	}
	items, err := state.PendingSyncs(t.Context(), "first", 1, 10, false)
	if err != nil {
		t.Fatal(err)
	}
	if len(items) != 0 {
		t.Fatalf("PendingSyncs() claimed legacy rows: %#v", items)
	}
	var item SyncItem
	var updatedAt int64
	var lastError string
	if err := state.db.QueryRowContext(t.Context(), `
		SELECT id, anilist_id, episode, attempts, last_error, updated_at FROM unowned_sync_queue`,
	).Scan(&item.ID, &item.MediaID, &item.Episode, &item.Attempts, &lastError, &updatedAt); err != nil {
		t.Fatal(err)
	}
	if item != (SyncItem{ID: 1, MediaID: 20, Episode: 7, Attempts: 2}) || lastError != "offline" || updatedAt != 400 {
		t.Fatalf("unowned update = %#v, %q, %d", item, lastError, updatedAt)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	state, err = Open(path)
	if err != nil {
		t.Fatalf("reopen current schema: %v", err)
	}
	defer state.Close()
	if got := databaseVersion(t, state.db); got != schemaVersion {
		t.Fatalf("user_version after reopen = %d, want %d", got, schemaVersion)
	}
}

func TestMigrateV3PreservesMediaWithUnknownAiredEpisodes(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db := createLegacyDatabase(t, path, 3)
	mustExec(t, db, `INSERT INTO media VALUES
		(30, 'Planned', '/planned.jpg', 12, 100),
		(31, 'Unannounced', '/unannounced.jpg', 0, 100)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if got := databaseVersion(t, state.db); got != schemaVersion {
		t.Fatalf("user_version = %d, want %d", got, schemaVersion)
	}
	var kind, defaultValue string
	var notNull int
	if err := state.db.QueryRowContext(t.Context(), `
		SELECT type, "notnull", dflt_value FROM pragma_table_info('media')
		WHERE name = 'aired_episodes'`).Scan(&kind, &notNull, &defaultValue); err != nil {
		t.Fatal(err)
	}
	if kind != "INTEGER" || notNull != 1 || defaultValue != "-1" {
		t.Fatalf("aired_episodes column = (%q, %d, %q), want (INTEGER, 1, -1)", kind, notNull, defaultValue)
	}
	for _, want := range []MediaInfo{
		{ID: 30, Title: "Planned", PreviewPath: "/planned.jpg", Episodes: 12, AiredEpisodes: -1},
		{ID: 31, Title: "Unannounced", PreviewPath: "/unannounced.jpg", Episodes: 0, AiredEpisodes: -1},
	} {
		media, found, err := state.CachedMedia(t.Context(), want.ID)
		if err != nil || !found || media != want {
			t.Fatalf("CachedMedia() = %#v, %v, %v, want %#v", media, found, err, want)
		}
		items, err := state.SearchMedia(t.Context(), want.Title)
		if err != nil || len(items) != 1 || items[0] != want {
			t.Fatalf("SearchMedia() = %#v, %v, want [%#v]", items, err, want)
		}
		var updatedAt int64
		if err := state.db.QueryRowContext(t.Context(), `
			SELECT updated_at FROM media WHERE anilist_id = ?`, want.ID).Scan(&updatedAt); err != nil {
			t.Fatal(err)
		}
		if updatedAt != 100 {
			t.Fatalf("media %d updated_at = %d, want 100", want.ID, updatedAt)
		}
	}
}

func TestMigrateV4IndexesLatestProgressPerTitle(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db := createLegacyDatabase(t, path, 4)
	mustExec(t, db, `INSERT INTO watch_progress VALUES (20, 9, 0, 0, 1, 200, 1), (20, 2, 0, 0, 1, 100, 2)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()

	var id, parent, unused int
	var detail string
	if err := state.db.QueryRowContext(t.Context(), `
		EXPLAIN QUERY PLAN SELECT episode FROM watch_progress
		WHERE anilist_id = 20 ORDER BY write_seq DESC LIMIT 1`,
	).Scan(&id, &parent, &unused, &detail); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(detail, "watch_progress_media_write_seq") {
		t.Fatalf("latest per-title progress query plan = %q", detail)
	}
	progress, found, err := state.MediaProgress(t.Context(), 20)
	if err != nil || !found || progress.Episode != 2 {
		t.Fatalf("MediaProgress() = %#v, %v, %v; want episode 2", progress, found, err)
	}
}

func TestConcurrentOpenMigratesSharedDatabase(t *testing.T) {
	for _, version := range []int{0, 4} {
		t.Run(strconv.Itoa(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "anime.db")
			if version != 0 {
				db := createLegacyDatabase(t, path, version)
				mustExec(t, db, `PRAGMA journal_mode = WAL`)
				mustExec(t, db, `INSERT INTO media (anilist_id, title, updated_at) VALUES (25, 'Original', 100)`)
				if err := db.Close(); err != nil {
					t.Fatal(err)
				}
			}

			start := make(chan struct{})
			var workers sync.WaitGroup
			for range 12 {
				workers.Go(func() {
					<-start
					state, err := Open(path)
					if err != nil {
						t.Error(err)
						return
					}
					defer state.Close()
					var got int
					if err := state.db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&got); err != nil || got != schemaVersion {
						t.Errorf("user_version = %d, %v; want %d", got, err, schemaVersion)
					}
					if version != 0 {
						media, found, err := state.CachedMedia(t.Context(), 25)
						if err != nil || !found || media.Title != "Original" {
							t.Errorf("migrated media = %#v, %v, %v", media, found, err)
						}
					}
				})
			}
			close(start)
			workers.Wait()
		})
	}
}

func TestMigrateV6PreservesPendingIntentsAndSequence(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db := createLegacyDatabase(t, path, 6)
	mustExec(t, db, `INSERT INTO sync_queue (id, credential, anilist_id, episode, attempts, updated_at)
		VALUES (2, 'first', 10, 8, 3, 200), (20, 'first', 11, 9, 0, 300)`)
	mustExec(t, db, `DELETE FROM sync_queue WHERE id = 20`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	ctx := t.Context()
	items, err := state.PendingSyncs(ctx, "first", 1, 10, false)
	if err != nil || len(items) != 1 || items[0] != (SyncItem{ID: 2, MediaID: 10, Episode: 8, PeakEpisode: 8, Attempts: 3}) {
		t.Fatalf("migrated intents = %#v, %v", items, err)
	}
	if err := state.EnqueueSync(ctx, "first", 10, 3); err != nil {
		t.Fatal(err)
	}
	items, err = state.PendingSyncs(ctx, "first", 1, 10, false)
	if err != nil || len(items) != 1 || items[0].ID <= 20 || items[0].Episode != 3 || items[0].PeakEpisode != 8 {
		t.Fatalf("new intent after migration = %#v, %v", items, err)
	}
}

func TestMigratePopulatedUnversionedDatabase(t *testing.T) {
	for _, version := range []int{1, 2} {
		t.Run("v"+strconv.Itoa(version), func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "anime.db")
			db := createLegacyDatabase(t, path, version)
			mustExec(t, db, `INSERT INTO provider_mappings VALUES (25, 'allanime', 'show-25', 100)`)
			mustExec(t, db, `INSERT INTO watch_progress VALUES (25, 3, 15, 25, 0, 200)`)
			if version == 2 {
				mustExec(t, db, `INSERT INTO media VALUES (25, 'Unversioned', '/preview.jpg', 12, 300)`)
				mustExec(t, db, `INSERT INTO sync_queue (anilist_id, episode, attempts, last_error, updated_at)
					VALUES (25, 3, 1, 'retry', 400)`)
			}
			mustExec(t, db, `PRAGMA user_version = 0`)
			if err := db.Close(); err != nil {
				t.Fatal(err)
			}

			state, err := Open(path)
			if err != nil {
				t.Fatal(err)
			}
			defer state.Close()
			if got := databaseVersion(t, state.db); got != schemaVersion {
				t.Fatalf("user_version = %d, want %d", got, schemaVersion)
			}
			providerID, found, err := state.ProviderMapping(t.Context(), 25, "allanime")
			if err != nil {
				t.Fatal(err)
			}
			if !found || providerID != "show-25" {
				t.Fatalf("ProviderMapping() = %q, %v", providerID, found)
			}
			progress, found, err := state.Progress(t.Context(), 25, 3)
			if err != nil {
				t.Fatal(err)
			}
			if !found || progress.Position != 15 {
				t.Fatalf("Progress() = %#v, %v", progress, found)
			}
			if version == 2 {
				entries, err := state.ResumeEntries(t.Context(), 10)
				if err != nil {
					t.Fatal(err)
				}
				if len(entries) != 1 || entries[0].Title != "Unversioned" || entries[0].Episode != 3 {
					t.Fatalf("ResumeEntries() = %#v", entries)
				}
				items, err := state.PendingSyncs(t.Context(), "first", 1, 10, false)
				if err != nil {
					t.Fatal(err)
				}
				if len(items) != 0 {
					t.Fatalf("PendingSyncs() = %#v", items)
				}
				var attempts int
				if err := state.db.QueryRowContext(t.Context(), `SELECT attempts FROM unowned_sync_queue`).Scan(&attempts); err != nil || attempts != 1 {
					t.Fatalf("unowned attempts = %d, %v; want 1", attempts, err)
				}
			}
		})
	}
}

func TestMigrateEmptyUnversionedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	if err := db.PingContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer state.Close()
	if got := databaseVersion(t, state.db); got != schemaVersion {
		t.Fatalf("user_version = %d, want %d", got, schemaVersion)
	}
	for _, table := range []string{"provider_mappings", "watch_progress", "media", "sync_queue", "progress_write_sequence"} {
		assertTableExists(t, state.db, table)
	}
}

func TestRejectsMalformedPopulatedUnversionedDatabase(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	mustExec(t, db, `CREATE TABLE provider_mappings (
		anilist_id INTEGER NOT NULL,
		provider TEXT NOT NULL,
		provider_id TEXT NOT NULL,
		updated_at INTEGER NOT NULL,
		PRIMARY KEY (anilist_id, provider)
	)`)
	mustExec(t, db, `CREATE TABLE watch_progress (
		anilist_id INTEGER NOT NULL,
		episode INTEGER NOT NULL,
		position REAL NOT NULL DEFAULT 0,
		PRIMARY KEY (anilist_id, episode)
	)`)
	mustExec(t, db, `INSERT INTO watch_progress VALUES (31, 4, 17)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "unsupported populated unversioned SQLite schema") {
		t.Fatalf("Open() error = %v, want unsupported populated schema", err)
	}
	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := databaseVersion(t, db); got != 0 {
		t.Fatalf("user_version = %d after rejected inference, want 0", got)
	}
	var count int
	if err := db.QueryRowContext(t.Context(), `SELECT COUNT(*) FROM watch_progress`).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("watch_progress row count = %d after rejection, want 1", count)
	}
}

func TestMigrationFailureDoesNotAdvanceVersion(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	db := createLegacyDatabase(t, path, 1)
	mustExec(t, db, `CREATE TABLE media (wrong_column INTEGER)`)
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}

	if _, err := Open(path); err == nil {
		t.Fatal("Open() succeeded for an invalid v1 schema")
	}
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := databaseVersion(t, db); got != 1 {
		t.Fatalf("user_version = %d after failed migration, want 1", got)
	}
	assertTableMissing(t, db, "sync_queue")
}

func TestOpenRejectsNewerSchema(t *testing.T) {
	path := filepath.Join(t.TempDir(), "anime.db")
	state, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	if err := state.SaveProgress(t.Context(), Progress{MediaID: 30, Episode: 1, Position: 9}); err != nil {
		t.Fatal(err)
	}
	if err := state.Close(); err != nil {
		t.Fatal(err)
	}

	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	newerVersion := schemaVersion + 1
	mustExec(t, db, `PRAGMA user_version = `+strconv.Itoa(newerVersion))
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := Open(path); err == nil || !strings.Contains(err.Error(), "unsupported SQLite schema version "+strconv.Itoa(newerVersion)) {
		t.Fatalf("Open() error = %v, want unsupported newer schema", err)
	}

	db, err = sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if got := databaseVersion(t, db); got != newerVersion {
		t.Fatalf("user_version = %d after rejected open, want %d", got, newerVersion)
	}
	var position float64
	if err := db.QueryRowContext(t.Context(), `SELECT position FROM watch_progress WHERE anilist_id = 30`).Scan(&position); err != nil {
		t.Fatal(err)
	}
	if position != 9 {
		t.Fatalf("preserved position = %v, want 9", position)
	}
}

func createLegacyDatabase(t *testing.T, path string, version int) *sql.DB {
	t.Helper()
	db, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	statements := []string{
		`CREATE TABLE provider_mappings (
			anilist_id INTEGER NOT NULL,
			provider TEXT NOT NULL,
			provider_id TEXT NOT NULL,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (anilist_id, provider)
		)`,
		`CREATE TABLE watch_progress (
			anilist_id INTEGER NOT NULL,
			episode INTEGER NOT NULL,
			position REAL NOT NULL DEFAULT 0,
			duration REAL NOT NULL DEFAULT 0,
			completed INTEGER NOT NULL DEFAULT 0,
			updated_at INTEGER NOT NULL,
			PRIMARY KEY (anilist_id, episode)
		)`,
	}
	if version >= 2 {
		statements = append(statements,
			`CREATE TABLE media (
				anilist_id INTEGER PRIMARY KEY,
				title TEXT NOT NULL,
				preview_path TEXT NOT NULL DEFAULT '',
				episodes INTEGER NOT NULL DEFAULT 0,
				updated_at INTEGER NOT NULL
			)`,
			`CREATE TABLE sync_queue (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				anilist_id INTEGER NOT NULL,
				episode INTEGER NOT NULL,
				attempts INTEGER NOT NULL DEFAULT 0,
				last_error TEXT NOT NULL DEFAULT '',
				updated_at INTEGER NOT NULL,
				UNIQUE (anilist_id, episode)
			)`,
		)
	}
	if version >= 3 {
		statements = append(statements,
			`ALTER TABLE watch_progress ADD COLUMN write_seq INTEGER NOT NULL DEFAULT 0`,
			`CREATE UNIQUE INDEX watch_progress_write_seq ON watch_progress(write_seq)`,
			`CREATE TABLE progress_write_sequence (
				id INTEGER PRIMARY KEY CHECK (id = 1),
				value INTEGER NOT NULL
			)`,
			`INSERT INTO progress_write_sequence (id, value) VALUES (1, 0)`,
		)
	}
	if version >= 4 {
		statements = append(statements, `ALTER TABLE media ADD COLUMN aired_episodes INTEGER NOT NULL DEFAULT -1`)
	}
	if version >= 5 {
		statements = append(statements, `CREATE INDEX watch_progress_media_write_seq ON watch_progress(anilist_id, write_seq DESC)`)
	}
	if version >= 6 {
		statements = append(statements,
			`ALTER TABLE sync_queue RENAME TO unowned_sync_queue`,
			`CREATE TABLE sync_queue (
				id INTEGER PRIMARY KEY AUTOINCREMENT,
				credential TEXT NOT NULL CHECK (credential <> ''),
				anilist_id INTEGER NOT NULL,
				episode INTEGER NOT NULL,
				attempts INTEGER NOT NULL DEFAULT 0,
				last_error TEXT NOT NULL DEFAULT '',
				updated_at INTEGER NOT NULL,
				UNIQUE (credential, anilist_id)
			)`,
		)
	}
	for _, statement := range statements {
		mustExec(t, db, statement)
	}
	mustExec(t, db, `PRAGMA user_version = `+strconv.Itoa(version))
	return db
}

func mustExec(t *testing.T, db *sql.DB, statement string) {
	t.Helper()
	if _, err := db.ExecContext(t.Context(), statement); err != nil {
		t.Fatalf("execute %q: %v", statement, err)
	}
}

func databaseVersion(t *testing.T, db *sql.DB) int {
	t.Helper()
	var version int
	if err := db.QueryRowContext(t.Context(), `PRAGMA user_version`).Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

func assertColumnExists(t *testing.T, db *sql.DB, table, column string) {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), `PRAGMA table_info(`+table+`)`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	for rows.Next() {
		var cid, notNull, primaryKey int
		var name, columnType string
		var defaultValue any
		if err := rows.Scan(&cid, &name, &columnType, &notNull, &defaultValue, &primaryKey); err != nil {
			t.Fatal(err)
		}
		if name == column {
			return
		}
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	t.Fatalf("column %s.%s does not exist", table, column)
}

func assertTableExists(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	var count int
	if err := db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 1 {
		t.Fatalf("table %s does not exist", table)
	}
}

func assertTableMissing(t *testing.T, db *sql.DB, table string) {
	t.Helper()
	var count int
	if err := db.QueryRowContext(t.Context(), `
		SELECT COUNT(*) FROM sqlite_schema WHERE type = 'table' AND name = ?`, table).Scan(&count); err != nil {
		t.Fatal(err)
	}
	if count != 0 {
		t.Fatalf("table %s exists after rolled-back migration", table)
	}
}
