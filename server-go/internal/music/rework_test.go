package music

import (
	"context"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type orderingQueueStore struct {
	mu      sync.Mutex
	writes  []string
	cleared int
	closed  atomic.Bool
	writeAfterClose atomic.Bool
	blockFirst      chan struct{}
	firstStarted    chan struct{}
	once            sync.Once
}

func (s *orderingQueueStore) LoadPlaybackState(context.Context) (PlaybackStateRecord, bool, error) {
	return PlaybackStateRecord{}, false, nil
}

func (s *orderingQueueStore) SavePlaybackState(_ context.Context, state PlaybackStateRecord) error {
	if s.closed.Load() {
		s.writeAfterClose.Store(true)
	}
	if s.blockFirst != nil {
		s.once.Do(func() {
			close(s.firstStarted)
			<-s.blockFirst
		})
	}
	s.mu.Lock()
	s.writes = append(s.writes, state.Current.Path)
	s.mu.Unlock()
	return nil
}

func (s *orderingQueueStore) ClearPlaybackState(context.Context) error {
	if s.closed.Load() {
		s.writeAfterClose.Store(true)
	}
	s.mu.Lock()
	s.cleared++
	s.mu.Unlock()
	return nil
}

func (s *orderingQueueStore) Close() error {
	s.closed.Store(true)
	return nil
}

func TestPlayerPersistenceOrderingAndCloseGuard(t *testing.T) {
	store := &orderingQueueStore{
		blockFirst:   make(chan struct{}),
		firstStarted: make(chan struct{}),
	}
	p := NewPlayer(nil, nil, WithQueueStore(store))

	// seq=2 finishes first while seq=1 is released later; stale seq=1 must be dropped.
	rec1 := PlaybackStateRecord{HasCurrent: true, Current: SongItem{Path: "song-1"}}
	rec2 := PlaybackStateRecord{HasCurrent: true, Current: SongItem{Path: "song-2"}}

	done := make(chan struct{})
	go func() {
		defer close(done)
		p.persistSnapshot(store, rec2, 2)
	}()
	<-store.firstStarted
	close(store.blockFirst)
	<-done

	p.persistSnapshot(store, rec1, 1)

	store.mu.Lock()
	writes := append([]string(nil), store.writes...)
	store.mu.Unlock()
	if len(writes) != 1 || writes[0] != "song-2" {
		t.Fatalf("expected stale seq=1 dropped and only song-2 saved, got %v", writes)
	}

	// Tracked onSongChange callback must complete before ClosePersistence returns.
	var songDone atomic.Bool
	p2 := NewPlayer(nil, nil,
		WithQueueStore(store),
		WithOnSongChange(func(_ SongItem) {
			time.Sleep(40 * time.Millisecond)
			songDone.Store(true)
		}),
	)
	p2.playURL = func(string) error { return nil }
	p2.SetQueue([]SongItem{{Path: "song-3", URL: "http://127.0.0.1/3"}})
	p2.ClosePersistence()
	if !songDone.Load() {
		t.Fatal("expected ClosePersistence to wait for onSongChange callback")
	}

	_ = store.Close()
	p2.persistSnapshot(store, PlaybackStateRecord{HasCurrent: true, Current: SongItem{Path: "late"}}, 99)
	if store.writeAfterClose.Load() {
		t.Fatal("detected write after ClosePersistence/Close")
	}
}

func TestModuleStopWaitsForHandleRefresh(t *testing.T) {
	dir := t.TempDir()
	noWatch := 0.0
	cfg := MusicConfig{
		Enabled: true,
		Dirs:    []string{dir},
		HTTP:    HTTPConfig{Port: 0},
		Search:  SearchConfig{IndexFile: filepath.Join(dir, "idx.json"), DirWatchIntervalSec: &noWatch},
		History: HistoryConfig{
			File:          filepath.Join(dir, "story.json"),
			MusicFile:     filepath.Join(dir, "music.json"),
			FavoritesFile: filepath.Join(dir, "fav.json"),
			StateDB:       filepath.Join(dir, "state.db"),
		},
		Player: PlayerConfig{StatusPollSec: intPtrTest(0)},
	}
	m := New(&cfg)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := m.Start(ctx); err != nil {
		t.Fatalf("Start: %v", err)
	}
	p := m.getPlayer()
	p.speak = func(string) error { return nil }

	if !m.handleRefresh("刷新曲库") {
		t.Fatal("expected handleRefresh accepted")
	}
	if err := m.Stop(); err != nil {
		t.Fatalf("Stop: %v", err)
	}
	m.refreshingMu.Lock()
	stillRefreshing := m.refreshing
	m.refreshingMu.Unlock()
	if stillRefreshing {
		t.Fatal("expected Stop to wait until handleRefresh completes")
	}
}

func intPtrTest(v int) *int { return &v }
