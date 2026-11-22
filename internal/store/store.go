package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"modernc.org/sqlite"
	sqlite3 "modernc.org/sqlite/lib"
)

type Store struct {
	db       *sql.DB
	syncPath string
}

const (
	schemaVersion = 7
	busyTimeout   = 5 * time.Second
)

type columnShape struct {
	name         string
	kind         string
	notNull      int
	defaultValue string
	primaryKey   int
}

var legacyTableShapes = map[string][]columnShape{
	"provider_mappings": {
		{name: "anilist_id", kind: "INTEGER", notNull: 1, primaryKey: 1},
		{name: "provider", kind: "TEXT", notNull: 1, primaryKey: 2},
		{name: "provider_id", kind: "TEXT", notNull: 1},
		{name: "updated_at", kind: "INTEGER", notNull: 1},
	},
	"watch_progress": {
		{name: "anilist_id", kind: "INTEGER", notNull: 1, primaryKey: 1},
		{name: "episode", kind: "INTEGER", notNull: 1, primaryKey: 2},
		{name: "position", kind: "REAL", notNull: 1, defaultValue: "0"},
		{name: "duration", kind: "REAL", notNull: 1, defaultValue: "0"},
		{name: "completed", kind: "INTEGER", notNull: 1, defaultValue: "0"},
		{name: "updated_at", kind: "INTEGER", notNull: 1},
	},
	"media": {
		{name: "anilist_id", kind: "INTEGER", primaryKey: 1},
		{name: "title", kind: "TEXT", notNull: 1},
		{name: "preview_path", kind: "TEXT", notNull: 1, defaultValue: "''"},
		{name: "episodes", kind: "INTEGER", notNull: 1, defaultValue: "0"},
		{name: "updated_at", kind: "INTEGER", notNull: 1},
	},
	"sync_queue": {
		{name: "id", kind: "INTEGER", primaryKey: 1},
		{name: "anilist_id", kind: "INTEGER", notNull: 1},
		{name: "episode", kind: "INTEGER", notNull: 1},
		{name: "attempts", kind: "INTEGER", notNull: 1, defaultValue: "0"},
		{name: "last_error", kind: "TEXT", notNull: 1, defaultValue: "''"},
		{name: "updated_at", kind: "INTEGER", notNull: 1},
	},
}

type Progress struct {
	MediaID  int
	Episode  int
	Position float64
	Duration float64
	Complete bool
}

type MediaInfo struct {
	ID            int
	Title         string
	PreviewPath   string
	Episodes      int
	AiredEpisodes int // -1 means unknown; 0 means no episodes have aired.
}

type ResumeEntry struct {
	MediaID       int
	Title         string
	PreviewPath   string
	TotalEpisodes int
	Episode       int
	Position      float64
	Duration      float64
	Complete      bool
}

type SyncItem struct {
	ID          int64
	MediaID     int
	Episode     int
	PeakEpisode int
	Attempts    int
}

func StatePath() (string, error) {
	base := os.Getenv("XDG_STATE_HOME")
	if base == "" {
		home, err := os.UserHomeDir()
		if err != nil {
			return "", fmt.Errorf("resolve home directory: %w", err)
		}
		base = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(base, "tarragon", "anime.db"), nil
}

func Open(path string) (*Store, error) {
	path, err := filepath.Abs(path)
	if err != nil {
		return nil, fmt.Errorf("resolve SQLite path: %w", err)
	}
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return nil, fmt.Errorf("create state directory: %w", err)
	}
	dsn := url.URL{Scheme: "file", Path: path, RawQuery: fmt.Sprintf("_busy_timeout=%d&_txlock=immediate", busyTimeout.Milliseconds())}
	db, err := sql.Open("sqlite", dsn.String())
	if err != nil {
		return nil, fmt.Errorf("open SQLite: %w", err)
	}
	db.SetMaxOpenConns(1)
	store := &Store{db: db}
	if err := store.migrate(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	if err := os.Chmod(path, 0o600); err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("secure SQLite database: %w", err)
	}
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("resolve SQLite sync lock path: %w", err)
	}
	store.syncPath = resolved + ".sync.lock"
	return store, nil
}

func (s *Store) Close() error {
	return s.db.Close()
}

func (s *Store) ProviderMapping(ctx context.Context, mediaID int, provider string) (string, bool, error) {
	var providerID string
	err := s.db.QueryRowContext(ctx,
		`SELECT provider_id FROM provider_mappings WHERE anilist_id = ? AND provider = ?`,
		mediaID, provider,
	).Scan(&providerID)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, fmt.Errorf("query provider mapping: %w", err)
	}
	return providerID, true, nil
}

func (s *Store) SaveProviderMapping(ctx context.Context, mediaID int, provider, providerID string) error {
	_, err := s.db.ExecContext(ctx, `
		INSERT INTO provider_mappings (anilist_id, provider, provider_id, updated_at)
		VALUES (?, ?, ?, ?)
		ON CONFLICT(anilist_id, provider) DO UPDATE SET
			provider_id = excluded.provider_id,
			updated_at = excluded.updated_at`,
		mediaID, provider, providerID, time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("save provider mapping: %w", err)
	}
	return nil
}

func (s *Store) Progress(ctx context.Context, mediaID, episode int) (Progress, bool, error) {
	var progress Progress
	var complete int
	err := s.db.QueryRowContext(ctx, `
		SELECT anilist_id, episode, position, duration, completed
		FROM watch_progress WHERE anilist_id = ? AND episode = ?`,
		mediaID, episode,
	).Scan(&progress.MediaID, &progress.Episode, &progress.Position, &progress.Duration, &complete)
	if errors.Is(err, sql.ErrNoRows) {
		return Progress{}, false, nil
	}
	if err != nil {
		return Progress{}, false, fmt.Errorf("query watch progress: %w", err)
	}
	progress.Complete = complete != 0
	return progress, true, nil
}

func (s *Store) SaveProgress(ctx context.Context, progress Progress) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin watch progress save: %w", err)
	}
	defer tx.Rollback()

	var writeSeq int64
	if err := tx.QueryRowContext(ctx, `
		UPDATE progress_write_sequence
		SET value = value + 1
		WHERE id = 1
		RETURNING value`).Scan(&writeSeq); err != nil {
		return fmt.Errorf("advance watch progress sequence: %w", err)
	}
	_, err = tx.ExecContext(ctx, `
		INSERT INTO watch_progress (anilist_id, episode, position, duration, completed, updated_at, write_seq)
		VALUES (?, ?, ?, ?, ?, ?, ?)
		ON CONFLICT(anilist_id, episode) DO UPDATE SET
			position = excluded.position,
			duration = excluded.duration,
			completed = excluded.completed,
			updated_at = excluded.updated_at,
			write_seq = excluded.write_seq`,
		progress.MediaID, progress.Episode, progress.Position, progress.Duration,
		progress.Complete, time.Now().Unix(), writeSeq,
	)
	if err != nil {
		return fmt.Errorf("save watch progress: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit watch progress: %w", err)
	}
	return nil
}

func (s *Store) SaveMedia(ctx context.Context, media MediaInfo) error {
	_, err := s.saveMedia(ctx, media, false)
	return err
}

// SaveMediaSummary preserves an existing aired count when the summary doesn't know it.
func (s *Store) SaveMediaSummary(ctx context.Context, media MediaInfo) (int, error) {
	return s.saveMedia(ctx, media, true)
}

func (s *Store) saveMedia(ctx context.Context, media MediaInfo, summary bool) (int, error) {
	var airedEpisodes int
	err := s.db.QueryRowContext(ctx, `
		INSERT INTO media (anilist_id, title, preview_path, episodes, aired_episodes, updated_at)
		VALUES (?, ?, ?, ?, ?, ?)
		ON CONFLICT(anilist_id) DO UPDATE SET
			title = excluded.title,
			preview_path = excluded.preview_path,
			episodes = excluded.episodes,
			aired_episodes = CASE WHEN ? AND excluded.aired_episodes < 0
				THEN media.aired_episodes ELSE excluded.aired_episodes END,
			updated_at = excluded.updated_at
		RETURNING aired_episodes`,
		media.ID, media.Title, media.PreviewPath, media.Episodes, media.AiredEpisodes, time.Now().Unix(), summary,
	).Scan(&airedEpisodes)
	if err != nil {
		return 0, fmt.Errorf("save media %d: %w", media.ID, err)
	}
	return airedEpisodes, nil
}

func (s *Store) CachedMedia(ctx context.Context, mediaID int) (MediaInfo, bool, error) {
	var media MediaInfo
	err := s.db.QueryRowContext(ctx, `
		SELECT anilist_id, title, preview_path, episodes, aired_episodes
		FROM media WHERE anilist_id = ?`, mediaID).Scan(
		&media.ID, &media.Title, &media.PreviewPath, &media.Episodes, &media.AiredEpisodes,
	)
	if errors.Is(err, sql.ErrNoRows) {
		return MediaInfo{}, false, nil
	}
	if err != nil {
		return MediaInfo{}, false, fmt.Errorf("query cached media: %w", err)
	}
	return media, true, nil
}

func (s *Store) SearchMedia(ctx context.Context, query string) ([]MediaInfo, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT anilist_id, title, preview_path, episodes, aired_episodes
		FROM media WHERE lower(title) LIKE '%' || lower(?) || '%'
		ORDER BY updated_at DESC`, query)
	if err != nil {
		return nil, fmt.Errorf("search cached media: %w", err)
	}
	defer rows.Close()
	var result []MediaInfo
	for rows.Next() {
		var media MediaInfo
		if err := rows.Scan(&media.ID, &media.Title, &media.PreviewPath, &media.Episodes, &media.AiredEpisodes); err != nil {
			return nil, fmt.Errorf("scan cached media: %w", err)
		}
		result = append(result, media)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read cached media: %w", err)
	}
	return result, nil
}

// MediaProgress returns the most recently updated episode for a media entry,
// which is the episode a user expects to resume.
func (s *Store) MediaProgress(ctx context.Context, mediaID int) (Progress, bool, error) {
	var progress Progress
	var complete int
	err := s.db.QueryRowContext(ctx, `
		SELECT anilist_id, episode, position, duration, completed
		FROM watch_progress WHERE anilist_id = ?
		ORDER BY write_seq DESC LIMIT 1`,
		mediaID,
	).Scan(&progress.MediaID, &progress.Episode, &progress.Position, &progress.Duration, &complete)
	if errors.Is(err, sql.ErrNoRows) {
		return Progress{}, false, nil
	}
	if err != nil {
		return Progress{}, false, fmt.Errorf("query media progress: %w", err)
	}
	progress.Complete = complete != 0
	return progress, true, nil
}

func (s *Store) ResumeEntries(ctx context.Context, limit int) ([]ResumeEntry, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT w.anilist_id, m.title, m.preview_path, m.episodes,
		       w.episode, w.position, w.duration, w.completed
		FROM watch_progress w
		JOIN media m ON m.anilist_id = w.anilist_id
		WHERE w.rowid = (
			SELECT latest.rowid FROM watch_progress latest
			WHERE latest.anilist_id = w.anilist_id
			ORDER BY latest.write_seq DESC
			LIMIT 1
		)
		ORDER BY w.write_seq DESC
		LIMIT ?`, limit)
	if err != nil {
		return nil, fmt.Errorf("query resume entries: %w", err)
	}
	defer rows.Close()
	var entries []ResumeEntry
	for rows.Next() {
		var entry ResumeEntry
		var complete int
		if err := rows.Scan(
			&entry.MediaID, &entry.Title, &entry.PreviewPath, &entry.TotalEpisodes,
			&entry.Episode, &entry.Position, &entry.Duration, &complete,
		); err != nil {
			return nil, fmt.Errorf("scan resume entry: %w", err)
		}
		entry.Complete = complete != 0
		entries = append(entries, entry)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read resume entries: %w", err)
	}
	return entries, nil
}

func (s *Store) EnqueueSync(ctx context.Context, credential string, mediaID, episode int) error {
	// Retain each pending episode's own intent ID so a viewer's completion can retire older peaks.
	_, err := s.db.ExecContext(ctx, `
		INSERT OR REPLACE INTO sync_queue (credential, anilist_id, episode, updated_at)
		VALUES (?, ?, ?, ?)`,
		credential, mediaID, episode, time.Now().Unix(),
	)
	if err != nil {
		return fmt.Errorf("enqueue AniList sync: %w", err)
	}
	return nil
}

// LockSync serializes network sync without holding a SQLite transaction during requests.
func (s *Store) LockSync(ctx context.Context) (func(), error) {
	file, err := os.OpenFile(s.syncPath, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, fmt.Errorf("open AniList sync lock: %w", err)
	}
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for ctx.Err() == nil {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() { _ = file.Close() }, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EINTR {
			_ = file.Close()
			return nil, fmt.Errorf("lock AniList sync: %w", err)
		}
		select {
		case <-ctx.Done():
		case <-ticker.C:
		}
	}
	_ = file.Close()
	return nil, ctx.Err()
}

// PendingSyncs binds the credential to the verified viewer and selects intents under LockSync.
func (s *Store) PendingSyncs(ctx context.Context, credential string, viewerID, limit int, keepOlderPeaks bool) ([]SyncItem, error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return nil, fmt.Errorf("begin AniList viewer sync: %w", err)
	}
	defer tx.Rollback()
	result, err := tx.ExecContext(ctx, `
		INSERT INTO sync_viewers (credential, viewer_id) VALUES (?, ?)
		ON CONFLICT(credential) DO UPDATE SET viewer_id = excluded.viewer_id
		WHERE sync_viewers.viewer_id = excluded.viewer_id`, credential, viewerID)
	if err != nil {
		return nil, fmt.Errorf("bind AniList credential: %w", err)
	}
	matches, err := result.RowsAffected()
	if err != nil {
		return nil, fmt.Errorf("check AniList credential binding: %w", err)
	}
	if matches == 0 {
		return nil, fmt.Errorf("AniList credential was previously verified for a different viewer")
	}
	// An older intent discovered after verification may still raise remote progress.
	if !keepOlderPeaks {
		_, err = tx.ExecContext(ctx, `
			DELETE FROM sync_queue AS q WHERE credential = ? AND q.id <= (
				SELECT c.intent_id FROM sync_completions AS c
				WHERE c.viewer_id = ? AND c.anilist_id = q.anilist_id
			)`, credential, viewerID)
		if err != nil {
			return nil, fmt.Errorf("retire superseded AniList intents: %w", err)
		}
	}
	rows, err := tx.QueryContext(ctx, `
		WITH pending AS (
			SELECT q.id, q.anilist_id, q.episode, q.attempts, q.updated_at,
			       MAX(q.episode) OVER (PARTITION BY q.anilist_id) AS peak,
			       ROW_NUMBER() OVER (PARTITION BY q.anilist_id ORDER BY q.id DESC) AS recency
			FROM sync_viewers AS v JOIN sync_queue AS q ON v.credential = q.credential
			LEFT JOIN sync_completions AS c ON c.viewer_id = v.viewer_id AND c.anilist_id = q.anilist_id
			WHERE v.viewer_id = ? AND (? OR q.id > COALESCE(c.intent_id, 0))
		)
		SELECT id, anilist_id, episode, peak, attempts FROM pending
		WHERE recency = 1 ORDER BY updated_at, id LIMIT ?`, viewerID, keepOlderPeaks, limit)
	if err != nil {
		return nil, fmt.Errorf("query AniList sync queue: %w", err)
	}
	defer rows.Close()
	var items []SyncItem
	for rows.Next() {
		var item SyncItem
		if err := rows.Scan(&item.ID, &item.MediaID, &item.Episode, &item.PeakEpisode, &item.Attempts); err != nil {
			return nil, fmt.Errorf("scan AniList sync item: %w", err)
		}
		items = append(items, item)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("read AniList sync queue: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return nil, fmt.Errorf("commit AniList viewer sync: %w", err)
	}
	return items, nil
}

func (s *Store) CompleteSync(ctx context.Context, viewerID int, item SyncItem) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin AniList sync completion: %w", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `
		INSERT INTO sync_completions (viewer_id, anilist_id, intent_id) VALUES (?, ?, ?)
		ON CONFLICT(viewer_id, anilist_id) DO UPDATE
		SET intent_id = MAX(sync_completions.intent_id, excluded.intent_id)`,
		viewerID, item.MediaID, item.ID,
	); err != nil {
		return fmt.Errorf("record AniList sync completion: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `
		DELETE FROM sync_queue WHERE anilist_id = ? AND id <= ?
			AND credential IN (SELECT credential FROM sync_viewers WHERE viewer_id = ?)`,
		item.MediaID, item.ID, viewerID,
	); err != nil {
		return fmt.Errorf("retire completed AniList sync intents: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit AniList sync completion: %w", err)
	}
	return nil
}

func (s *Store) RecordSyncFailure(ctx context.Context, id int64, reason string) error {
	_, err := s.db.ExecContext(ctx, `
		UPDATE sync_queue
		SET attempts = attempts + 1, last_error = ?, updated_at = ?
		WHERE id = ?`, reason, time.Now().Unix(), id)
	if err != nil {
		return fmt.Errorf("record AniList sync failure: %w", err)
	}
	return nil
}

func (s *Store) migrate(ctx context.Context) error {
	if err := s.enableWAL(ctx); err != nil {
		return fmt.Errorf("enable SQLite WAL: %w", err)
	}
	// The connection uses BEGIN IMMEDIATE so user_version is read after acquiring the writer lock.
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin migration: %w", err)
	}
	defer tx.Rollback()
	var version int
	if err := tx.QueryRowContext(ctx, `PRAGMA user_version`).Scan(&version); err != nil {
		return fmt.Errorf("read SQLite schema version: %w", err)
	}
	if version > schemaVersion {
		return fmt.Errorf("unsupported SQLite schema version %d (latest supported is %d)", version, schemaVersion)
	}
	if version == 0 {
		inferredVersion, err := inferUnversionedSchema(ctx, tx)
		if err != nil {
			return err
		}
		if inferredVersion != 0 {
			if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, inferredVersion)); err != nil {
				return fmt.Errorf("record inferred SQLite schema version %d: %w", inferredVersion, err)
			}
			version = inferredVersion
		}
	}
	for version < schemaVersion {
		target := version + 1
		var statements []string
		switch target {
		case 1:
			statements = []string{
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
		case 2:
			statements = []string{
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
			}
		case 3:
			statements = []string{
				`ALTER TABLE watch_progress ADD COLUMN write_seq INTEGER NOT NULL DEFAULT 0`,
				`WITH ranked AS (
					SELECT rowid, ROW_NUMBER() OVER (
						ORDER BY updated_at, episode, anilist_id
					) AS write_seq
					FROM watch_progress
				)
				UPDATE watch_progress
				SET write_seq = (
					SELECT ranked.write_seq FROM ranked
					WHERE ranked.rowid = watch_progress.rowid
				)`,
				`CREATE UNIQUE INDEX watch_progress_write_seq ON watch_progress(write_seq)`,
				`CREATE TABLE progress_write_sequence (
					id INTEGER PRIMARY KEY CHECK (id = 1),
					value INTEGER NOT NULL
				)`,
				`INSERT INTO progress_write_sequence (id, value)
				 SELECT 1, COALESCE(MAX(write_seq), 0) FROM watch_progress`,
			}
		case 4:
			statements = []string{
				`ALTER TABLE media ADD COLUMN aired_episodes INTEGER NOT NULL DEFAULT -1`,
			}
		case 5:
			statements = []string{
				`CREATE INDEX watch_progress_media_write_seq ON watch_progress(anilist_id, write_seq DESC)`,
			}
		case 6:
			// No credential can be inferred for older updates.
			statements = []string{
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
			}
		case 7:
			statements = []string{
				`ALTER TABLE sync_queue RENAME TO sync_queue_v6`,
				`CREATE TABLE sync_queue (
					id INTEGER PRIMARY KEY AUTOINCREMENT,
					credential TEXT NOT NULL CHECK (credential <> ''),
					anilist_id INTEGER NOT NULL,
					episode INTEGER NOT NULL,
					attempts INTEGER NOT NULL DEFAULT 0,
					last_error TEXT NOT NULL DEFAULT '',
					updated_at INTEGER NOT NULL,
					UNIQUE (credential, anilist_id, episode)
				)`,
				`INSERT INTO sync_queue SELECT * FROM sync_queue_v6`,
				`UPDATE sqlite_sequence SET seq = (
					SELECT MAX(seq) FROM sqlite_sequence WHERE name IN ('sync_queue', 'sync_queue_v6')
				) WHERE name = 'sync_queue'`,
				`INSERT INTO sqlite_sequence (name, seq)
					SELECT 'sync_queue', seq FROM sqlite_sequence WHERE name = 'sync_queue_v6'
					AND NOT EXISTS (SELECT 1 FROM sqlite_sequence WHERE name = 'sync_queue')`,
				`DROP TABLE sync_queue_v6`,
				`CREATE TABLE sync_viewers (
					credential TEXT NOT NULL PRIMARY KEY CHECK (credential <> ''),
					viewer_id INTEGER NOT NULL CHECK (viewer_id > 0)
				)`,
				`CREATE INDEX sync_viewers_by_id ON sync_viewers(viewer_id)`,
				`CREATE TABLE sync_completions (
					viewer_id INTEGER NOT NULL,
					anilist_id INTEGER NOT NULL,
					intent_id INTEGER NOT NULL,
					PRIMARY KEY (viewer_id, anilist_id)
				)`,
			}
		default:
			return fmt.Errorf("no migration for SQLite schema version %d", target)
		}
		for _, statement := range statements {
			if _, err := tx.ExecContext(ctx, statement); err != nil {
				return fmt.Errorf("migrate SQLite schema to version %d: %w", target, err)
			}
		}
		if _, err := tx.ExecContext(ctx, fmt.Sprintf(`PRAGMA user_version = %d`, target)); err != nil {
			return fmt.Errorf("record SQLite schema version %d: %w", target, err)
		}
		version = target
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit migration: %w", err)
	}
	return nil
}

func (s *Store) enableWAL(ctx context.Context) error {
	ctx, cancel := context.WithTimeout(ctx, busyTimeout)
	defer cancel()
	ticker := time.NewTicker(25 * time.Millisecond)
	defer ticker.Stop()
	for {
		_, err := s.db.ExecContext(ctx, `PRAGMA journal_mode = WAL`)
		var sqliteErr *sqlite.Error
		// SQLite can skip its busy handler while two openers switch journal mode.
		if !errors.As(err, &sqliteErr) || sqliteErr.Code()&0xff != sqlite3.SQLITE_BUSY {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-ticker.C:
		}
	}
}

func inferUnversionedSchema(ctx context.Context, tx *sql.Tx) (int, error) {
	rows, err := tx.QueryContext(ctx, `
		SELECT name FROM sqlite_schema
		WHERE type = 'table' AND name NOT LIKE 'sqlite_%'
		ORDER BY name`)
	if err != nil {
		return 0, fmt.Errorf("inspect unversioned SQLite schema: %w", err)
	}
	var tables []string
	for rows.Next() {
		var table string
		if err := rows.Scan(&table); err != nil {
			rows.Close()
			return 0, fmt.Errorf("inspect unversioned SQLite table: %w", err)
		}
		tables = append(tables, table)
	}
	if err := rows.Close(); err != nil {
		return 0, fmt.Errorf("inspect unversioned SQLite tables: %w", err)
	}
	if len(tables) == 0 {
		return 0, nil
	}

	var version int
	switch {
	case slices.Equal(tables, []string{"provider_mappings", "watch_progress"}):
		version = 1
	case slices.Equal(tables, []string{"media", "provider_mappings", "sync_queue", "watch_progress"}):
		version = 2
	default:
		return 0, fmt.Errorf("unsupported populated unversioned SQLite schema: tables %s do not match v1 or v2", strings.Join(tables, ", "))
	}
	for _, table := range tables {
		if err := validateLegacyTable(ctx, tx, table); err != nil {
			return 0, fmt.Errorf("unsupported populated unversioned SQLite schema: %w", err)
		}
	}
	if version == 2 {
		unique, err := hasUniqueColumns(ctx, tx, "sync_queue", []string{"anilist_id", "episode"})
		if err != nil {
			return 0, fmt.Errorf("inspect unversioned SQLite sync queue: %w", err)
		}
		if !unique {
			return 0, errors.New("unsupported populated unversioned SQLite schema: sync_queue lacks its media/episode uniqueness constraint")
		}
	}
	return version, nil
}

func validateLegacyTable(ctx context.Context, tx *sql.Tx, table string) error {
	rows, err := tx.QueryContext(ctx, `PRAGMA table_info(`+table+`)`)
	if err != nil {
		return fmt.Errorf("inspect table %s: %w", table, err)
	}
	defer rows.Close()
	var columns []columnShape
	for rows.Next() {
		var cid int
		var column columnShape
		var defaultValue sql.NullString
		if err := rows.Scan(
			&cid, &column.name, &column.kind, &column.notNull, &defaultValue, &column.primaryKey,
		); err != nil {
			return fmt.Errorf("inspect table %s column: %w", table, err)
		}
		column.kind = strings.ToUpper(column.kind)
		if defaultValue.Valid {
			column.defaultValue = defaultValue.String
		}
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return fmt.Errorf("inspect table %s columns: %w", table, err)
	}
	if !slices.Equal(columns, legacyTableShapes[table]) {
		return fmt.Errorf("table %s does not match the supported schema", table)
	}
	return nil
}

func hasUniqueColumns(ctx context.Context, tx *sql.Tx, table string, want []string) (bool, error) {
	rows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_index_list(?) WHERE "unique" = 1`, table)
	if err != nil {
		return false, err
	}
	var indexes []string
	for rows.Next() {
		var index string
		if err := rows.Scan(&index); err != nil {
			rows.Close()
			return false, err
		}
		indexes = append(indexes, index)
	}
	if err := rows.Close(); err != nil {
		return false, err
	}
	for _, index := range indexes {
		indexRows, err := tx.QueryContext(ctx, `SELECT name FROM pragma_index_info(?) ORDER BY seqno`, index)
		if err != nil {
			return false, err
		}
		var columns []string
		for indexRows.Next() {
			var column string
			if err := indexRows.Scan(&column); err != nil {
				indexRows.Close()
				return false, err
			}
			columns = append(columns, column)
		}
		if err := indexRows.Close(); err != nil {
			return false, err
		}
		if slices.Equal(columns, want) {
			return true, nil
		}
	}
	return false, nil
}
