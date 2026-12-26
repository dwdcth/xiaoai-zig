package music

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// PlaybackStateRecord captures the complete queue, current track, progress, and mode for restart recovery.
type PlaybackStateRecord struct {
	Current    SongItem     `json:"current"`
	HasCurrent bool         `json:"has_current"`
	Queue      []SongItem   `json:"queue,omitempty"`
	Playlist   []SongItem   `json:"playlist,omitempty"`
	History    []SongItem   `json:"history,omitempty"`
	PositionMs int64        `json:"position_ms"`
	Mode       PlaybackMode `json:"mode"`
	Paused     bool         `json:"paused"`
	UpdatedAt  time.Time    `json:"updated_at"`
}

// QueueStore persists and restores PlaybackStateRecord across service restarts.
type QueueStore interface {
	LoadPlaybackState(ctx context.Context) (PlaybackStateRecord, bool, error)
	SavePlaybackState(ctx context.Context, state PlaybackStateRecord) error
	ClearPlaybackState(ctx context.Context) error
	Close() error
}

// SQLiteQueueStore is a pure-Go SQLite implementation of QueueStore using modernc.org/sqlite.
type SQLiteQueueStore struct {
	db   *sql.DB
	path string
}

// OpenSQLiteQueueStore opens (creating parent dirs as needed) and migrates the playback state DB.
func OpenSQLiteQueueStore(path string) (*SQLiteQueueStore, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, fmt.Errorf("music state db path is empty")
	}
	if p != ":memory:" && !strings.HasPrefix(p, "file:") {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, fmt.Errorf("create music state db dir: %w", err)
		}
	}
	db, err := sql.Open("sqlite", p)
	if err != nil {
		return nil, fmt.Errorf("open music state sqlite %q: %w", p, err)
	}
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &SQLiteQueueStore{db: db, path: p}
	if err := s.init(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

func (s *SQLiteQueueStore) init(ctx context.Context) error {
	if _, err := s.db.ExecContext(ctx, `PRAGMA busy_timeout = 5000;`); err != nil {
		return fmt.Errorf("music sqlite busy_timeout: %w", err)
	}
	if s.path != ":memory:" {
		if _, err := s.db.ExecContext(ctx, `PRAGMA journal_mode = WAL;`); err != nil {
			return fmt.Errorf("music sqlite journal_mode: %w", err)
		}
	}
	const schema = `
CREATE TABLE IF NOT EXISTS music_playback_state (
	id         INTEGER PRIMARY KEY CHECK (id = 1),
	state_json TEXT    NOT NULL,
	updated_at INTEGER NOT NULL
);`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("music sqlite migrate: %w", err)
	}
	return nil
}

// Path returns the configured SQLite database path.
func (s *SQLiteQueueStore) Path() string { return s.path }

// LoadPlaybackState reads the latest persisted playback queue and progress.
func (s *SQLiteQueueStore) LoadPlaybackState(ctx context.Context) (PlaybackStateRecord, bool, error) {
	if s == nil || s.db == nil {
		return PlaybackStateRecord{}, false, nil
	}
	var raw string
	var updatedMs int64
	err := s.db.QueryRowContext(ctx, `SELECT state_json, updated_at FROM music_playback_state WHERE id = 1`).Scan(&raw, &updatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return PlaybackStateRecord{}, false, nil
	}
	if err != nil {
		return PlaybackStateRecord{}, false, fmt.Errorf("load playback state: %w", err)
	}
	var rec PlaybackStateRecord
	if err := json.Unmarshal([]byte(raw), &rec); err != nil {
		return PlaybackStateRecord{}, false, fmt.Errorf("decode playback state: %w", err)
	}
	if rec.UpdatedAt.IsZero() && updatedMs > 0 {
		rec.UpdatedAt = time.UnixMilli(updatedMs)
	}
	return rec, true, nil
}

// SavePlaybackState atomically upserts the single persisted playback state row.
func (s *SQLiteQueueStore) SavePlaybackState(ctx context.Context, state PlaybackStateRecord) error {
	if s == nil || s.db == nil {
		return nil
	}
	if state.UpdatedAt.IsZero() {
		state.UpdatedAt = time.Now()
	}
	data, err := json.Marshal(state)
	if err != nil {
		return fmt.Errorf("marshal playback state: %w", err)
	}
	_, err = s.db.ExecContext(ctx, `
INSERT INTO music_playback_state (id, state_json, updated_at)
VALUES (1, ?, ?)
ON CONFLICT(id) DO UPDATE SET
	state_json = excluded.state_json,
	updated_at = excluded.updated_at
`, string(data), state.UpdatedAt.UnixMilli())
	if err != nil {
		return fmt.Errorf("save playback state: %w", err)
	}
	return nil
}

// ClearPlaybackState removes the persisted playback state row.
func (s *SQLiteQueueStore) ClearPlaybackState(ctx context.Context) error {
	if s == nil || s.db == nil {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `DELETE FROM music_playback_state WHERE id = 1`)
	return err
}

// Close closes the underlying SQLite handle.
func (s *SQLiteQueueStore) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}
