package memory

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	_ "modernc.org/sqlite"
)

// DefaultSpeakerID is used when an event does not carry a speaker_id.
const DefaultSpeakerID = "default"

// Message represents a single persisted conversation turn scoped by speaker_id.
type Message struct {
	ID         int64     `json:"id"`
	SpeakerID  string    `json:"speaker_id"`
	SessionKey string    `json:"session_key"`
	Role       string    `json:"role"`
	Content    string    `json:"content"`
	Provider   string    `json:"provider,omitempty"`
	CreatedAt  time.Time `json:"created_at"`
}

// MessageQuery filters persisted conversation messages.
type MessageQuery struct {
	SpeakerID  string
	SessionKey string
	Limit      int
	Offset     int
	Ascending  bool
}

// Fact represents a speaker-scoped long-term factual memory entry.
type Fact struct {
	ID        int64     `json:"id"`
	SpeakerID string    `json:"speaker_id"`
	Key       string    `json:"fact_key"`
	Value     string    `json:"fact_value"`
	Source    string    `json:"source"`
	UpdatedAt time.Time `json:"updated_at"`
}

// SessionRecord maps a speaker session key to an external agent conversation ID.
type SessionRecord struct {
	SessionKey     string    `json:"session_key"`
	SpeakerID      string    `json:"speaker_id"`
	ConversationID string    `json:"conversation_id"`
	CreatedAt      time.Time `json:"created_at"`
	UpdatedAt      time.Time `json:"updated_at"`
}

// SpeakerSummary aggregates memory and session counters for one speaker.
type SpeakerSummary struct {
	SpeakerID      string     `json:"speaker_id"`
	MessageCount   int        `json:"message_count"`
	FactCount      int        `json:"fact_count"`
	ConversationID string     `json:"conversation_id,omitempty"`
	LastActiveAt   *time.Time `json:"last_active_at,omitempty"`
}

// Stats summarizes table counts across the memory store.
type Stats struct {
	Speakers int `json:"speakers"`
	Messages int `json:"messages"`
	Facts    int `json:"facts"`
	Sessions int `json:"sessions"`
}

// Store persists speaker-scoped conversation history, long-term facts,
// scheduled reminders, and speaker-session-to-agent-conversation mappings in pure-Go SQLite.
type Store struct {
	db      *sql.DB
	path    string
	nowFunc func() time.Time
	hasFTS  bool
}

// Reminder represents a persisted scheduled voice reminder.
type Reminder struct {
	ID         int64     `json:"id"`
	SpeakerID  string    `json:"speaker_id"`
	Content    string    `json:"content"`
	FireAt     time.Time `json:"fire_at"`
	RepeatRule string    `json:"repeat_rule,omitempty"` // "" | "daily" | "weekdays"
	Status     string    `json:"status"`                // "pending" | "fired" | "cancelled"
	CreatedAt  time.Time `json:"created_at"`
}

// NormalizeSpeakerID normalizes empty or whitespace speaker identifiers to DefaultSpeakerID.
func NormalizeSpeakerID(id string) string {
	trimmed := strings.TrimSpace(id)
	if trimmed == "" {
		return DefaultSpeakerID
	}
	return trimmed
}

// DefaultSessionKey builds the canonical session key for a speaker.
func DefaultSessionKey(speakerID string) string {
	return "speaker:" + NormalizeSpeakerID(speakerID)
}

// Open opens (creating parent directories if needed) and migrates a SQLite memory store.
// Pass ":memory:" for an ephemeral in-memory database (useful in tests).
func Open(path string) (*Store, error) {
	p := strings.TrimSpace(path)
	if p == "" {
		return nil, fmt.Errorf("memory db path is empty")
	}
	if p != ":memory:" && !strings.HasPrefix(p, "file:") {
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return nil, fmt.Errorf("create memory db dir: %w", err)
		}
	}

	dsn := p
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, fmt.Errorf("open sqlite %q: %w", p, err)
	}
	// SQLite handles single-writer concurrency cleanly when serialized through one connection.
	db.SetMaxOpenConns(1)
	db.SetMaxIdleConns(1)

	s := &Store{
		db:      db,
		path:    p,
		nowFunc: time.Now,
	}
	if err := s.init(context.Background()); err != nil {
		_ = db.Close()
		return nil, err
	}
	return s, nil
}

// Path returns the configured database path.
func (s *Store) Path() string { return s.path }

// Close closes the underlying SQLite database handle.
func (s *Store) Close() error {
	if s == nil || s.db == nil {
		return nil
	}
	return s.db.Close()
}

func (s *Store) init(ctx context.Context) error {
	pragmas := []string{
		`PRAGMA busy_timeout = 5000;`,
		`PRAGMA foreign_keys = ON;`,
		`PRAGMA temp_store = MEMORY;`,
		`PRAGMA cache_size = -8192;`,
	}
	if s.path != ":memory:" {
		pragmas = append(pragmas,
			`PRAGMA journal_mode = WAL;`,
			`PRAGMA synchronous = NORMAL;`,
			`PRAGMA mmap_size = 67108864;`,
		)
	}
	for _, stmt := range pragmas {
		if _, err := s.db.ExecContext(ctx, stmt); err != nil {
			return fmt.Errorf("sqlite pragma %q: %w", stmt, err)
		}
	}

	const schema = `
CREATE TABLE IF NOT EXISTS sessions (
	session_key     TEXT PRIMARY KEY,
	speaker_id      TEXT NOT NULL,
	conversation_id TEXT NOT NULL DEFAULT '',
	created_at      INTEGER NOT NULL,
	updated_at      INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_sessions_speaker ON sessions(speaker_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS messages (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	speaker_id  TEXT NOT NULL,
	session_key TEXT NOT NULL DEFAULT '',
	role        TEXT NOT NULL,
	content     TEXT NOT NULL,
	provider    TEXT NOT NULL DEFAULT '',
	created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_messages_speaker ON messages(speaker_id, id DESC);
CREATE INDEX IF NOT EXISTS idx_messages_session ON messages(session_key, id DESC);

CREATE TABLE IF NOT EXISTS facts (
	id         INTEGER PRIMARY KEY AUTOINCREMENT,
	speaker_id TEXT NOT NULL,
	fact_key   TEXT NOT NULL,
	fact_value TEXT NOT NULL,
	source     TEXT NOT NULL DEFAULT 'user',
	updated_at INTEGER NOT NULL,
	UNIQUE(speaker_id, fact_key)
);
CREATE INDEX IF NOT EXISTS idx_facts_speaker ON facts(speaker_id, updated_at DESC);

CREATE TABLE IF NOT EXISTS reminders (
	id          INTEGER PRIMARY KEY AUTOINCREMENT,
	speaker_id  TEXT NOT NULL DEFAULT 'default',
	content     TEXT NOT NULL,
	fire_at_ms  INTEGER NOT NULL,
	repeat_rule TEXT NOT NULL DEFAULT '',
	status      TEXT NOT NULL DEFAULT 'pending',
	created_at  INTEGER NOT NULL
);
CREATE INDEX IF NOT EXISTS idx_reminders_pending ON reminders(status, fire_at_ms ASC);
`
	if _, err := s.db.ExecContext(ctx, schema); err != nil {
		return fmt.Errorf("migrate sqlite schema: %w", err)
	}
	// Enable FTS5 for message recall when supported by the SQLite driver; otherwise SearchMessages uses LIKE.
	const ftsSchema = `
CREATE VIRTUAL TABLE IF NOT EXISTS messages_fts USING fts5(content, speaker_id UNINDEXED, content='messages', content_rowid='id');
CREATE TRIGGER IF NOT EXISTS messages_ai AFTER INSERT ON messages BEGIN
	INSERT INTO messages_fts(rowid, content, speaker_id) VALUES (new.id, new.content, new.speaker_id);
END;
CREATE TRIGGER IF NOT EXISTS messages_ad AFTER DELETE ON messages BEGIN
	INSERT INTO messages_fts(messages_fts, rowid, content, speaker_id) VALUES('delete', old.id, old.content, old.speaker_id);
END;
`
	if _, err := s.db.ExecContext(ctx, ftsSchema); err == nil {
		s.hasFTS = true
	}
	return nil
}

// AppendMessage inserts a conversation message for a speaker and ensures the session row exists.
func (s *Store) AppendMessage(ctx context.Context, msg Message) (int64, error) {
	speakerID := NormalizeSpeakerID(msg.SpeakerID)
	sessionKey := strings.TrimSpace(msg.SessionKey)
	if sessionKey == "" {
		sessionKey = DefaultSessionKey(speakerID)
	}
	role := strings.TrimSpace(msg.Role)
	if role == "" {
		return 0, fmt.Errorf("message role is required")
	}
	content := strings.TrimSpace(msg.Content)
	if content == "" {
		return 0, fmt.Errorf("message content is required")
	}
	ts := msg.CreatedAt
	if ts.IsZero() {
		ts = s.nowFunc()
	}
	ms := ts.UnixMilli()

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO sessions (session_key, speaker_id, conversation_id, created_at, updated_at)
VALUES (?, ?, '', ?, ?)
ON CONFLICT(session_key) DO UPDATE SET
	speaker_id = excluded.speaker_id,
	updated_at = excluded.updated_at
`, sessionKey, speakerID, ms, ms); err != nil {
		return 0, fmt.Errorf("touch session: %w", err)
	}

	res, err := tx.ExecContext(ctx, `
INSERT INTO messages (speaker_id, session_key, role, content, provider, created_at)
VALUES (?, ?, ?, ?, ?, ?)
`, speakerID, sessionKey, role, content, strings.TrimSpace(msg.Provider), ms)
	if err != nil {
		return 0, fmt.Errorf("insert message: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("last insert id: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit message: %w", err)
	}
	return id, nil
}

// AppendTurn inserts a user+assistant exchange and updates the session row in a single transaction.
func (s *Store) AppendTurn(ctx context.Context, speakerID, sessionKey, providerName, userText, assistantReply string) error {
	speaker := NormalizeSpeakerID(speakerID)
	sk := strings.TrimSpace(sessionKey)
	if sk == "" {
		sk = DefaultSessionKey(speaker)
	}
	u := strings.TrimSpace(userText)
	a := strings.TrimSpace(assistantReply)
	if u == "" || a == "" {
		return nil
	}
	ms := s.nowFunc().UnixMilli()
	prov := strings.TrimSpace(providerName)

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin tx: %w", err)
	}
	defer func() { _ = tx.Rollback() }()

	if _, err := tx.ExecContext(ctx, `
INSERT INTO sessions (session_key, speaker_id, conversation_id, created_at, updated_at)
VALUES (?, ?, '', ?, ?)
ON CONFLICT(session_key) DO UPDATE SET
	speaker_id = excluded.speaker_id,
	updated_at = excluded.updated_at
`, sk, speaker, ms, ms); err != nil {
		return fmt.Errorf("touch session: %w", err)
	}
	const ins = `INSERT INTO messages (speaker_id, session_key, role, content, provider, created_at) VALUES (?, ?, ?, ?, ?, ?)`
	if _, err := tx.ExecContext(ctx, ins, speaker, sk, "user", u, prov, ms); err != nil {
		return fmt.Errorf("insert user message: %w", err)
	}
	if _, err := tx.ExecContext(ctx, ins, speaker, sk, "assistant", a, prov, ms+1); err != nil {
		return fmt.Errorf("insert assistant message: %w", err)
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit turn: %w", err)
	}
	return nil
}

// RecentMessages returns up to limit most recent messages for speakerID in chronological order.
func (s *Store) RecentMessages(ctx context.Context, speakerID string, limit int) ([]Message, error) {
	if limit <= 0 {
		return nil, nil
	}
	speaker := NormalizeSpeakerID(speakerID)
	rows, err := s.db.QueryContext(ctx, `
SELECT id, speaker_id, session_key, role, content, provider, created_at
FROM messages
WHERE speaker_id = ?
ORDER BY id DESC
LIMIT ?
`, speaker, limit)
	if err != nil {
		return nil, fmt.Errorf("query recent messages: %w", err)
	}
	defer rows.Close()

	var rev []Message
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, err
		}
		rev = append(rev, m)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	for i, j := 0, len(rev)-1; i < j; i, j = i+1, j-1 {
		rev[i], rev[j] = rev[j], rev[i]
	}
	return rev, nil
}

// ListMessages queries messages with optional speaker/session filtering and pagination.
// It returns the matching page and the total matching row count.
func (s *Store) ListMessages(ctx context.Context, q MessageQuery) ([]Message, int, error) {
	limit := q.Limit
	if limit <= 0 {
		limit = 50
	}
	if limit > 500 {
		limit = 500
	}
	offset := q.Offset
	if offset < 0 {
		offset = 0
	}

	var conds []string
	var args []any
	if sp := strings.TrimSpace(q.SpeakerID); sp != "" {
		conds = append(conds, "speaker_id = ?")
		args = append(args, sp)
	}
	if sk := strings.TrimSpace(q.SessionKey); sk != "" {
		conds = append(conds, "session_key = ?")
		args = append(args, sk)
	}
	where := ""
	if len(conds) > 0 {
		where = "WHERE " + strings.Join(conds, " AND ")
	}

	var total int
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages "+where, args...).Scan(&total); err != nil {
		return nil, 0, fmt.Errorf("count messages: %w", err)
	}

	order := "DESC"
	if q.Ascending {
		order = "ASC"
	}
	queryArgs := append(append([]any(nil), args...), limit, offset)
	rows, err := s.db.QueryContext(ctx,
		"SELECT id, speaker_id, session_key, role, content, provider, created_at FROM messages "+where+" ORDER BY id "+order+" LIMIT ? OFFSET ?",
		queryArgs...,
	)
	if err != nil {
		return nil, 0, fmt.Errorf("list messages: %w", err)
	}
	defer rows.Close()

	out := make([]Message, 0)
	for rows.Next() {
		m, err := scanMessage(rows)
		if err != nil {
			return nil, 0, err
		}
		out = append(out, m)
	}
	if err := rows.Err(); err != nil {
		return nil, 0, err
	}
	return out, total, nil
}

// ClearMessages deletes persisted messages for speakerID, or all messages when speakerID is empty.
func (s *Store) ClearMessages(ctx context.Context, speakerID string) (int64, error) {
	var (
		res sql.Result
		err error
	)
	if sp := strings.TrimSpace(speakerID); sp == "" {
		res, err = s.db.ExecContext(ctx, "DELETE FROM messages")
	} else {
		res, err = s.db.ExecContext(ctx, "DELETE FROM messages WHERE speaker_id = ?", sp)
	}
	if err != nil {
		return 0, fmt.Errorf("clear messages: %w", err)
	}
	return res.RowsAffected()
}

// UpsertFact inserts or updates a long-term factual memory scoped to speaker_id and fact_key.
func (s *Store) UpsertFact(ctx context.Context, fact Fact) (Fact, error) {
	speakerID := NormalizeSpeakerID(fact.SpeakerID)
	key := strings.TrimSpace(fact.Key)
	value := strings.TrimSpace(fact.Value)
	if key == "" {
		return Fact{}, fmt.Errorf("fact_key is required")
	}
	if value == "" {
		return Fact{}, fmt.Errorf("fact_value is required")
	}
	source := strings.TrimSpace(fact.Source)
	if source == "" {
		source = "user"
	}
	ts := fact.UpdatedAt
	if ts.IsZero() {
		ts = s.nowFunc()
	}
	ms := ts.UnixMilli()

	var out Fact
	var updatedMs int64
	err := s.db.QueryRowContext(ctx, `
INSERT INTO facts (speaker_id, fact_key, fact_value, source, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(speaker_id, fact_key) DO UPDATE SET
	fact_value = excluded.fact_value,
	source     = excluded.source,
	updated_at = excluded.updated_at
RETURNING id, speaker_id, fact_key, fact_value, source, updated_at
`, speakerID, key, value, source, ms).Scan(&out.ID, &out.SpeakerID, &out.Key, &out.Value, &out.Source, &updatedMs)
	if err != nil {
		return Fact{}, fmt.Errorf("upsert fact: %w", err)
	}
	out.UpdatedAt = time.UnixMilli(updatedMs)
	return out, nil
}

// ListFacts returns factual memories optionally filtered by speakerID, newest update first.
func (s *Store) ListFacts(ctx context.Context, speakerID string, limit, offset int) ([]Fact, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}

	var (
		rows *sql.Rows
		err  error
	)
	if sp := strings.TrimSpace(speakerID); sp == "" {
		rows, err = s.db.QueryContext(ctx, `
SELECT id, speaker_id, fact_key, fact_value, source, updated_at
FROM facts
ORDER BY updated_at DESC, id DESC
LIMIT ? OFFSET ?
`, limit, offset)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT id, speaker_id, fact_key, fact_value, source, updated_at
FROM facts
WHERE speaker_id = ?
ORDER BY updated_at DESC, id DESC
LIMIT ? OFFSET ?
`, sp, limit, offset)
	}
	if err != nil {
		return nil, fmt.Errorf("list facts: %w", err)
	}
	defer rows.Close()

	out := make([]Fact, 0)
	for rows.Next() {
		var f Fact
		var ms int64
		if err := rows.Scan(&f.ID, &f.SpeakerID, &f.Key, &f.Value, &f.Source, &ms); err != nil {
			return nil, err
		}
		f.UpdatedAt = time.UnixMilli(ms)
		out = append(out, f)
	}
	return out, rows.Err()
}

// DeleteFact removes a fact by primary key ID.
func (s *Store) DeleteFact(ctx context.Context, id int64) (bool, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM facts WHERE id = ?", id)
	if err != nil {
		return false, fmt.Errorf("delete fact %d: %w", id, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// GetSession retrieves a session record by sessionKey.
func (s *Store) GetSession(ctx context.Context, sessionKey string) (SessionRecord, bool, error) {
	key := strings.TrimSpace(sessionKey)
	if key == "" {
		return SessionRecord{}, false, nil
	}
	var rec SessionRecord
	var createdMs, updatedMs int64
	err := s.db.QueryRowContext(ctx, `
SELECT session_key, speaker_id, conversation_id, created_at, updated_at
FROM sessions
WHERE session_key = ?
`, key).Scan(&rec.SessionKey, &rec.SpeakerID, &rec.ConversationID, &createdMs, &updatedMs)
	if errors.Is(err, sql.ErrNoRows) {
		return SessionRecord{}, false, nil
	}
	if err != nil {
		return SessionRecord{}, false, fmt.Errorf("get session %q: %w", key, err)
	}
	rec.CreatedAt = time.UnixMilli(createdMs)
	rec.UpdatedAt = time.UnixMilli(updatedMs)
	return rec, true, nil
}

// UpsertSession creates or updates a session-to-conversation mapping.
func (s *Store) UpsertSession(ctx context.Context, rec SessionRecord) error {
	key := strings.TrimSpace(rec.SessionKey)
	if key == "" {
		return fmt.Errorf("session_key is required")
	}
	speakerID := NormalizeSpeakerID(rec.SpeakerID)
	ts := rec.UpdatedAt
	if ts.IsZero() {
		ts = s.nowFunc()
	}
	created := rec.CreatedAt
	if created.IsZero() {
		created = ts
	}
	_, err := s.db.ExecContext(ctx, `
INSERT INTO sessions (session_key, speaker_id, conversation_id, created_at, updated_at)
VALUES (?, ?, ?, ?, ?)
ON CONFLICT(session_key) DO UPDATE SET
	speaker_id      = excluded.speaker_id,
	conversation_id = excluded.conversation_id,
	updated_at      = excluded.updated_at
`, key, speakerID, strings.TrimSpace(rec.ConversationID), created.UnixMilli(), ts.UnixMilli())
	if err != nil {
		return fmt.Errorf("upsert session %q: %w", key, err)
	}
	return nil
}

// GetConversationID satisfies provider.ConversationStore.
func (s *Store) GetConversationID(ctx context.Context, sessionKey string) (string, bool, error) {
	rec, ok, err := s.GetSession(ctx, sessionKey)
	if err != nil || !ok || rec.ConversationID == "" {
		return "", false, err
	}
	return rec.ConversationID, true, nil
}

// SetConversationID satisfies provider.ConversationStore.
func (s *Store) SetConversationID(ctx context.Context, sessionKey, speakerID, conversationID string) error {
	return s.UpsertSession(ctx, SessionRecord{
		SessionKey:     sessionKey,
		SpeakerID:      speakerID,
		ConversationID: conversationID,
	})
}

// ListSessions returns session records optionally filtered by speakerID, newest update first.
func (s *Store) ListSessions(ctx context.Context, speakerID string, limit, offset int) ([]SessionRecord, error) {
	if limit <= 0 {
		limit = 100
	}
	if limit > 500 {
		limit = 500
	}
	if offset < 0 {
		offset = 0
	}

	var (
		rows *sql.Rows
		err  error
	)
	if sp := strings.TrimSpace(speakerID); sp == "" {
		rows, err = s.db.QueryContext(ctx, `
SELECT session_key, speaker_id, conversation_id, created_at, updated_at
FROM sessions
ORDER BY updated_at DESC
LIMIT ? OFFSET ?
`, limit, offset)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT session_key, speaker_id, conversation_id, created_at, updated_at
FROM sessions
WHERE speaker_id = ?
ORDER BY updated_at DESC
LIMIT ? OFFSET ?
`, sp, limit, offset)
	}
	if err != nil {
		return nil, fmt.Errorf("list sessions: %w", err)
	}
	defer rows.Close()

	out := make([]SessionRecord, 0)
	for rows.Next() {
		var rec SessionRecord
		var createdMs, updatedMs int64
		if err := rows.Scan(&rec.SessionKey, &rec.SpeakerID, &rec.ConversationID, &createdMs, &updatedMs); err != nil {
			return nil, err
		}
		rec.CreatedAt = time.UnixMilli(createdMs)
		rec.UpdatedAt = time.UnixMilli(updatedMs)
		out = append(out, rec)
	}
	return out, rows.Err()
}

// DeleteSession deletes a session mapping by sessionKey.
func (s *Store) DeleteSession(ctx context.Context, sessionKey string) (bool, error) {
	res, err := s.db.ExecContext(ctx, "DELETE FROM sessions WHERE session_key = ?", strings.TrimSpace(sessionKey))
	if err != nil {
		return false, fmt.Errorf("delete session %q: %w", sessionKey, err)
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// ListSpeakers aggregates counters and latest conversation mapping for every known speaker_id.
func (s *Store) ListSpeakers(ctx context.Context) ([]SpeakerSummary, error) {
	rows, err := s.db.QueryContext(ctx, `
WITH all_speakers AS (
	SELECT speaker_id FROM messages
	UNION
	SELECT speaker_id FROM facts
	UNION
	SELECT speaker_id FROM sessions
),
msg_stats AS (
	SELECT speaker_id, COUNT(*) AS cnt, MAX(created_at) AS last_ts
	FROM messages
	GROUP BY speaker_id
),
fact_stats AS (
	SELECT speaker_id, COUNT(*) AS cnt, MAX(updated_at) AS last_ts
	FROM facts
	GROUP BY speaker_id
),
sess_stats AS (
	SELECT speaker_id,
	       MAX(updated_at) AS last_ts,
	       (SELECT s2.conversation_id
	        FROM sessions s2
	        WHERE s2.speaker_id = s1.speaker_id AND s2.conversation_id != ''
	        ORDER BY s2.updated_at DESC
	        LIMIT 1) AS conv_id
	FROM sessions s1
	GROUP BY speaker_id
)
SELECT a.speaker_id,
       COALESCE(m.cnt, 0),
       COALESCE(f.cnt, 0),
       COALESCE(ss.conv_id, ''),
       MAX(COALESCE(m.last_ts, 0), COALESCE(f.last_ts, 0), COALESCE(ss.last_ts, 0))
FROM all_speakers a
LEFT JOIN msg_stats m ON m.speaker_id = a.speaker_id
LEFT JOIN fact_stats f ON f.speaker_id = a.speaker_id
LEFT JOIN sess_stats ss ON ss.speaker_id = a.speaker_id
ORDER BY 5 DESC, a.speaker_id ASC
`)
	if err != nil {
		return nil, fmt.Errorf("list speakers: %w", err)
	}
	defer rows.Close()

	out := make([]SpeakerSummary, 0)
	for rows.Next() {
		var item SpeakerSummary
		var lastMs int64
		if err := rows.Scan(&item.SpeakerID, &item.MessageCount, &item.FactCount, &item.ConversationID, &lastMs); err != nil {
			return nil, err
		}
		if lastMs > 0 {
			t := time.UnixMilli(lastMs)
			item.LastActiveAt = &t
		}
		out = append(out, item)
	}
	return out, rows.Err()
}

// Stats returns aggregate row counts for admin status displays.
func (s *Store) Stats(ctx context.Context) (Stats, error) {
	var st Stats
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM messages").Scan(&st.Messages); err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM facts").Scan(&st.Facts); err != nil {
		return st, err
	}
	if err := s.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM sessions").Scan(&st.Sessions); err != nil {
		return st, err
	}
	speakers, err := s.ListSpeakers(ctx)
	if err != nil {
		return st, err
	}
	st.Speakers = len(speakers)
	return st, nil
}

func scanMessage(rows *sql.Rows) (Message, error) {
	var m Message
	var ms int64
	if err := rows.Scan(&m.ID, &m.SpeakerID, &m.SessionKey, &m.Role, &m.Content, &m.Provider, &ms); err != nil {
		return Message{}, err
	}
	m.CreatedAt = time.UnixMilli(ms)
	return m, nil
}

// --- Explicit Chinese fact extraction & prompt formatting ---

var (
	rememberPrefixRe = regexp.MustCompile(`(?:^|[，,、。\s])(?:请|你|帮我|给我)?(?:记住|记一下|记下来|牢记)[：:，,\s]*(.+)$`)
	factKVPatterns   = []struct {
		key      string
		multiKey bool
		re       *regexp.Regexp
	}{
		{"name", false, regexp.MustCompile(`^我(?:叫|的名字是|是)([^，。！？；,.!?]{1,16})`)},
		{"city", false, regexp.MustCompile(`^我(?:住|家|现在)?在([^，。！？；,.!?]{1,20})`)},
		{"city", false, regexp.MustCompile(`^我的城市是([^，。！？；,.!?]{1,20})`)},
		{"dislike", true, regexp.MustCompile(`^我(?:不|最不)(?:喜欢|爱)([^，。！？；,.!?]{1,30})`)},
		{"dislike", true, regexp.MustCompile(`^我(?:很|挺|特别|非常)?讨厌([^，。！？；,.!?]{1,30})`)},
		{"favorite", true, regexp.MustCompile(`^我(?:最|很|非常|特别|超|比较)?喜欢([^，。！？；,.!?]{1,30})`)},
		{"favorite", true, regexp.MustCompile(`^我(?:最|很|非常|特别|超|比较)?爱((?:吃|喝)[^，。！？；,.!?]{1,28})`)},
		{"birthday", false, regexp.MustCompile(`^我的生日是([^，。！？；,.!?]{1,20})`)},
	}
	implicitFactPatterns = []struct {
		key      string
		multiKey bool
		re       *regexp.Regexp
	}{
		{"dislike", true, regexp.MustCompile(`我(?:不|最不)(?:喜欢|爱)([^，。！？；,.!?]{1,30})`)},
		{"dislike", true, regexp.MustCompile(`我(?:很|挺|特别|非常)?讨厌([^，。！？；,.!?]{1,30})`)},
		{"favorite", true, regexp.MustCompile(`我(?:最|很|非常|特别|超|比较)?喜欢([^，。！？；,.!?]{1,30})`)},
		{"favorite", true, regexp.MustCompile(`我(?:最|很|非常|特别|超|比较)?爱((?:吃|喝)[^，。！？；,.!?]{1,28})`)},
		{"name", false, regexp.MustCompile(`我(?:叫|的名字是)([^，。！？；,.!?]{1,16})`)},
		{"city", false, regexp.MustCompile(`我(?:住|家)在([^，。！？；,.!?]{1,20})`)},
		{"city", false, regexp.MustCompile(`我的城市是([^，。！？；,.!?]{1,20})`)},
		{"birthday", false, regexp.MustCompile(`我的生日是([^，。！？；,.!?]{1,20})`)},
	}
	questionTokens = []string{
		"?", "？", "吗", "呢", "么", "什么", "啥", "哪", "谁", "怎么", "几", "多少",
		"是不是", "对不对", "有没有", "叫啥", "干啥", "吃啥", "喜欢啥",
	}
)

func isQuestionText(s string) bool {
	for _, tok := range questionTokens {
		if strings.Contains(s, tok) {
			return true
		}
	}
	return false
}

func isTrivialPronoun(val string) bool {
	switch val {
	case "这", "那", "你", "他", "她", "它":
		return true
	default:
		return false
	}
}

func makeFactKey(base string, multiKey bool, val string) string {
	if multiKey {
		return base + ":" + truncateRunes(val, 20)
	}
	return base
}

// ExtractFactsFromText extracts explicit speaker facts when the utterance contains
// a remember directive (e.g. "记住我喜欢周杰伦", "请记住我叫小明") and also captures
// clear declarative self-statements (e.g. "我喜欢吃面条", "我不喜欢香菜") in non-questions.
func ExtractFactsFromText(speakerID, text string) []Fact {
	cleaned := strings.TrimSpace(text)
	if cleaned == "" {
		return nil
	}
	sp := NormalizeSpeakerID(speakerID)
	if m := rememberPrefixRe.FindStringSubmatch(cleaned); len(m) >= 2 {
		body := strings.Trim(strings.TrimSpace(m[1]), "。！？!?，, ")
		if body == "" || isQuestionText(body) {
			return nil
		}
		for _, pat := range factKVPatterns {
			if pm := pat.re.FindStringSubmatch(body); len(pm) >= 2 {
				val := strings.Trim(strings.TrimSpace(pm[1]), "。！？!?，, ")
				if val != "" && !isQuestionText(val) {
					return []Fact{{
						SpeakerID: sp,
						Key:       makeFactKey(pat.key, pat.multiKey, val),
						Value:     val,
						Source:    "auto",
					}}
				}
			}
		}
		return []Fact{{
			SpeakerID: sp,
			Key:       "note:" + truncateRunes(body, 24),
			Value:     body,
			Source:    "auto",
		}}
	}

	if isQuestionText(cleaned) {
		return nil
	}
	var out []Fact
	seen := make(map[string]struct{})
	for _, pat := range implicitFactPatterns {
		if pm := pat.re.FindStringSubmatch(cleaned); len(pm) >= 2 {
			val := strings.Trim(strings.TrimSpace(pm[1]), "。！？!?，, ")
			if val == "" || isQuestionText(val) {
				continue
			}
			if (pat.key == "favorite" || pat.key == "dislike") && isTrivialPronoun(val) {
				continue
			}
			// Prevent "我不喜欢X" from also matching the shorter "我喜欢X" pattern.
			if pat.key == "favorite" {
				if _, hasDislike := seen["dislike:"+truncateRunes(val, 20)]; hasDislike {
					continue
				}
			}
			k := makeFactKey(pat.key, pat.multiKey, val)
			if _, ok := seen[k]; ok {
				continue
			}
			seen[k] = struct{}{}
			out = append(out, Fact{
				SpeakerID: sp,
				Key:       k,
				Value:     val,
				Source:    "auto",
			})
		}
	}
	return out
}

// FormatFactsPrompt formats speaker facts into a compact system prompt block.
func FormatFactsPrompt(speakerID string, facts []Fact) string {
	if len(facts) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString(fmt.Sprintf("[说话人 %s 的长期记忆]\n", NormalizeSpeakerID(speakerID)))
	for _, f := range facts {
		b.WriteString("- ")
		switch {
		case f.Key == "name":
			b.WriteString("姓名: ")
		case f.Key == "city":
			b.WriteString("城市: ")
		case f.Key == "birthday":
			b.WriteString("生日: ")
		case f.Key == "favorite" || strings.HasPrefix(f.Key, "favorite:"):
			b.WriteString("喜欢: ")
		case f.Key == "dislike" || strings.HasPrefix(f.Key, "dislike:"):
			b.WriteString("不喜欢: ")
		case strings.HasPrefix(f.Key, "note:"):
			// Print body directly without key prefix.
		default:
			if f.Key != f.Value {
				b.WriteString(f.Key)
				b.WriteString(": ")
			}
		}
		b.WriteString(f.Value)
		b.WriteByte('\n')
	}
	return strings.TrimRight(b.String(), "\n")
}

func truncateRunes(s string, max int) string {
	r := []rune(s)
	if len(r) <= max {
		return s
	}
	return string(r[:max])
}

// --- Full-text / keyword memory recall ---

// SearchMessages searches a speaker's persisted messages (FTS5 when available, with LIKE fallback for CJK substrings).
func (s *Store) SearchMessages(ctx context.Context, speakerID, query string, limit int) ([]Message, error) {
	speaker := NormalizeSpeakerID(speakerID)
	q := strings.TrimSpace(query)
	if q == "" {
		return nil, nil
	}
	if limit <= 0 {
		limit = 8
	}
	if s.hasFTS && isSimpleASCIIQuery(q) {
		ftsQ := `"` + strings.ReplaceAll(q, `"`, `""`) + `"`
		rows, err := s.db.QueryContext(ctx, `
SELECT m.id, m.speaker_id, m.session_key, m.role, m.content, m.provider, m.created_at
FROM messages_fts f
JOIN messages m ON m.id = f.rowid
WHERE m.speaker_id = ? AND messages_fts MATCH ?
ORDER BY m.id DESC
LIMIT ?
`, speaker, ftsQ, limit)
		if err == nil {
			defer rows.Close()
			var out []Message
			for rows.Next() {
				m, serr := scanMessage(rows)
				if serr != nil {
					return nil, serr
				}
				out = append(out, m)
			}
			if rows.Err() == nil && len(out) > 0 {
				return out, nil
			}
		}
	}
	like := "%" + q + "%"
	rows, err := s.db.QueryContext(ctx, `
SELECT id, speaker_id, session_key, role, content, provider, created_at
FROM messages
WHERE speaker_id = ? AND content LIKE ?
ORDER BY id DESC
LIMIT ?
`, speaker, like, limit)
	if err != nil {
		return nil, fmt.Errorf("search messages: %w", err)
	}
	defer rows.Close()
	out := make([]Message, 0)
	for rows.Next() {
		m, serr := scanMessage(rows)
		if serr != nil {
			return nil, serr
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// SearchFacts searches a speaker's facts matching query in fact_key or fact_value.
func (s *Store) SearchFacts(ctx context.Context, speakerID, query string, limit int) ([]Fact, error) {
	speaker := NormalizeSpeakerID(speakerID)
	q := strings.TrimSpace(query)
	if limit <= 0 {
		limit = 10
	}
	like := "%" + q + "%"
	rows, err := s.db.QueryContext(ctx, `
SELECT id, speaker_id, fact_key, fact_value, source, updated_at
FROM facts
WHERE speaker_id = ? AND (fact_key LIKE ? OR fact_value LIKE ?)
ORDER BY updated_at DESC
LIMIT ?
`, speaker, like, like, limit)
	if err != nil {
		return nil, fmt.Errorf("search facts: %w", err)
	}
	defer rows.Close()
	out := make([]Fact, 0)
	for rows.Next() {
		var f Fact
		var ms int64
		if err := rows.Scan(&f.ID, &f.SpeakerID, &f.Key, &f.Value, &f.Source, &ms); err != nil {
			return nil, err
		}
		f.UpdatedAt = time.UnixMilli(ms)
		out = append(out, f)
	}
	return out, rows.Err()
}

func isSimpleASCIIQuery(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x80 {
			return false
		}
	}
	return true
}

// --- Persistent voice reminders ---

// CreateReminder persists a new pending reminder.
func (s *Store) CreateReminder(ctx context.Context, r Reminder) (Reminder, error) {
	speaker := NormalizeSpeakerID(r.SpeakerID)
	content := strings.TrimSpace(r.Content)
	if content == "" {
		return Reminder{}, fmt.Errorf("reminder content is required")
	}
	if r.FireAt.IsZero() {
		return Reminder{}, fmt.Errorf("reminder fire_at is required")
	}
	repeat := strings.ToLower(strings.TrimSpace(r.RepeatRule))
	if repeat != "" && repeat != "daily" && repeat != "weekdays" {
		repeat = ""
	}
	now := s.nowFunc()
	res, err := s.db.ExecContext(ctx, `
INSERT INTO reminders (speaker_id, content, fire_at_ms, repeat_rule, status, created_at)
VALUES (?, ?, ?, ?, 'pending', ?)
`, speaker, content, r.FireAt.UnixMilli(), repeat, now.UnixMilli())
	if err != nil {
		return Reminder{}, fmt.Errorf("create reminder: %w", err)
	}
	id, err := res.LastInsertId()
	if err != nil {
		return Reminder{}, err
	}
	return Reminder{
		ID:         id,
		SpeakerID:  speaker,
		Content:    content,
		FireAt:     r.FireAt,
		RepeatRule: repeat,
		Status:     "pending",
		CreatedAt:  now,
	}, nil
}

// ListReminders lists pending reminders (all speakers if speakerID == "").
func (s *Store) ListReminders(ctx context.Context, speakerID string, limit int) ([]Reminder, error) {
	if limit <= 0 {
		limit = 20
	}
	var rows *sql.Rows
	var err error
	if strings.TrimSpace(speakerID) == "" {
		rows, err = s.db.QueryContext(ctx, `
SELECT id, speaker_id, content, fire_at_ms, repeat_rule, status, created_at
FROM reminders WHERE status = 'pending'
ORDER BY fire_at_ms ASC LIMIT ?`, limit)
	} else {
		rows, err = s.db.QueryContext(ctx, `
SELECT id, speaker_id, content, fire_at_ms, repeat_rule, status, created_at
FROM reminders WHERE status = 'pending' AND speaker_id = ?
ORDER BY fire_at_ms ASC LIMIT ?`, NormalizeSpeakerID(speakerID), limit)
	}
	if err != nil {
		return nil, fmt.Errorf("list reminders: %w", err)
	}
	defer rows.Close()
	return scanReminders(rows)
}

// ListDueReminders returns all pending reminders whose fire_at_ms <= now.
func (s *Store) ListDueReminders(ctx context.Context, now time.Time, limit int) ([]Reminder, error) {
	if limit <= 0 {
		limit = 10
	}
	rows, err := s.db.QueryContext(ctx, `
SELECT id, speaker_id, content, fire_at_ms, repeat_rule, status, created_at
FROM reminders WHERE status = 'pending' AND fire_at_ms <= ?
ORDER BY fire_at_ms ASC LIMIT ?`, now.UnixMilli(), limit)
	if err != nil {
		return nil, fmt.Errorf("list due reminders: %w", err)
	}
	defer rows.Close()
	return scanReminders(rows)
}

// MarkReminderFired marks a one-shot reminder as 'fired' or reschedules repeating reminders ('daily', 'weekdays').
func (s *Store) MarkReminderFired(ctx context.Context, r Reminder, now time.Time) error {
	switch r.RepeatRule {
	case "daily":
		next := nextRecurringTime(r.FireAt, now, false)
		_, err := s.db.ExecContext(ctx, `UPDATE reminders SET fire_at_ms = ? WHERE id = ?`, next.UnixMilli(), r.ID)
		return err
	case "weekdays":
		next := nextRecurringTime(r.FireAt, now, true)
		_, err := s.db.ExecContext(ctx, `UPDATE reminders SET fire_at_ms = ? WHERE id = ?`, next.UnixMilli(), r.ID)
		return err
	default:
		_, err := s.db.ExecContext(ctx, `UPDATE reminders SET status = 'fired' WHERE id = ?`, r.ID)
		return err
	}
}

func nextRecurringTime(prev, now time.Time, weekdaysOnly bool) time.Time {
	next := prev.AddDate(0, 0, 1)
	for !next.After(now) || (weekdaysOnly && (next.Weekday() == time.Saturday || next.Weekday() == time.Sunday)) {
		next = next.AddDate(0, 0, 1)
	}
	return next
}

// CancelReminder cancels a pending reminder by ID (or all pending reminders matching content when id <= 0).
func (s *Store) CancelReminder(ctx context.Context, speakerID string, id int64, matchText string) (int64, error) {
	if id > 0 {
		res, err := s.db.ExecContext(ctx, `UPDATE reminders SET status = 'cancelled' WHERE id = ? AND status = 'pending'`, id)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	speaker := NormalizeSpeakerID(speakerID)
	q := strings.TrimSpace(matchText)
	if q == "" {
		res, err := s.db.ExecContext(ctx, `UPDATE reminders SET status = 'cancelled' WHERE speaker_id = ? AND status = 'pending'`, speaker)
		if err != nil {
			return 0, err
		}
		return res.RowsAffected()
	}
	res, err := s.db.ExecContext(ctx, `UPDATE reminders SET status = 'cancelled' WHERE speaker_id = ? AND status = 'pending' AND content LIKE ?`, speaker, "%"+q+"%")
	if err != nil {
		return 0, err
	}
	return res.RowsAffected()
}

func scanReminders(rows *sql.Rows) ([]Reminder, error) {
	out := make([]Reminder, 0)
	for rows.Next() {
		var r Reminder
		var fireMs, createdMs int64
		if err := rows.Scan(&r.ID, &r.SpeakerID, &r.Content, &fireMs, &r.RepeatRule, &r.Status, &createdMs); err != nil {
			return nil, err
		}
		r.FireAt = time.UnixMilli(fireMs)
		r.CreatedAt = time.UnixMilli(createdMs)
		out = append(out, r)
	}
	return out, rows.Err()
}
