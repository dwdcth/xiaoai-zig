package agent

import (
	"context"
	"log"
	"sync"
	"time"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/memory"
)

// SpeakFunc delivers a proactive spoken reminder to the device session.
type SpeakFunc func(ctx context.Context, sess *device.Session, text string) error

// ReminderService polls persisted SQLite reminders and speaks them proactively when due.
type ReminderService struct {
	store   *memory.Store
	sess    *device.Session
	speakFn SpeakFunc
	nowFunc func() time.Time

	mu     sync.Mutex
	cancel context.CancelFunc
	wg     sync.WaitGroup
}

// NewReminderService constructs a ReminderService backed by store.
func NewReminderService(store *memory.Store, sess *device.Session, speakFn SpeakFunc) *ReminderService {
	return &ReminderService{
		store:   store,
		sess:    sess,
		speakFn: speakFn,
		nowFunc: time.Now,
	}
}

// SetSession updates the active device session reference.
func (s *ReminderService) SetSession(sess *device.Session) {
	s.mu.Lock()
	s.sess = sess
	s.mu.Unlock()
}

// Store returns the backing memory.Store.
func (s *ReminderService) Store() *memory.Store {
	return s.store
}

// Start launches the 1-second reminder polling loop.
func (s *ReminderService) Start(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	s.mu.Lock()
	if s.cancel != nil {
		s.mu.Unlock()
		return
	}
	rctx, cancel := context.WithCancel(ctx)
	s.cancel = cancel
	s.wg.Add(1)
	s.mu.Unlock()

	go func() {
		defer s.wg.Done()
		ticker := time.NewTicker(time.Second)
		defer ticker.Stop()
		for {
			select {
			case <-rctx.Done():
				return
			case <-ticker.C:
				s.Tick(rctx)
			}
		}
	}()
}

// Stop halts the reminder loop and waits for exit.
func (s *ReminderService) Stop() {
	if s == nil {
		return
	}
	s.mu.Lock()
	cancel := s.cancel
	s.cancel = nil
	s.mu.Unlock()
	if cancel != nil {
		cancel()
	}
	s.wg.Wait()
}

// Tick checks and fires due reminders. Deferred automatically if AI is currently speaking.
func (s *ReminderService) Tick(ctx context.Context) {
	if s == nil || s.store == nil {
		return
	}
	now := s.nowFunc()
	due, err := s.store.ListDueReminders(ctx, now, 5)
	if err != nil || len(due) == 0 {
		return
	}
	s.mu.Lock()
	sess := s.sess
	speakFn := s.speakFn
	s.mu.Unlock()
	if sess == nil || speakFn == nil {
		return
	}
	if sess.AISpeaking() {
		// Defer until the current reply finishes speaking.
		return
	}

	for _, r := range due {
		if ctx.Err() != nil {
			return
		}
		if err := s.store.MarkReminderFired(ctx, r, now); err != nil {
			log.Printf("⚠️ [reminder] mark fired failed id=%d: %v", r.ID, err)
			continue
		}
		msg := "提醒时间到啦：" + r.Content
		log.Printf("⏰ [reminder] firing id=%d speaker=%s text=%q", r.ID, r.SpeakerID, msg)
		if err := speakFn(ctx, sess, msg); err != nil && ctx.Err() == nil {
			log.Printf("⚠️ [reminder] speak failed id=%d: %v", r.ID, err)
		}
	}
}
