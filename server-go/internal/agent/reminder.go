package agent

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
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

var (
	relReminderRe    = regexp.MustCompile(`^([0-9零一二两三四五六七八九十百]+)\s*(秒钟?|分钟?|小时)后?(?:提醒我|叫我|闹钟)\s*(.+)$`)
	listReminderRe   = regexp.MustCompile(`^(?:查看|看看|有哪些|我的|列出).{0,4}提醒`)
	cancelReminderRe = regexp.MustCompile(`^(?:取消|删除|清除)(?:所有|全部)?(?:我的)?(.{0,12})提醒`)
)

// TryHandleFastPathReminder handles unambiguous Chinese countdown/list/cancel reminder utterances
// directly in SQLite so they work with 0ms LLM latency even when a model skips tool calling.
func TryHandleFastPathReminder(ctx context.Context, store *memory.Store, speakerID, text string, now time.Time) (reply string, handled bool) {
	if store == nil {
		return "", false
	}
	clean := strings.Trim(strings.TrimSpace(text), "。！？!?，, ")
	if clean == "" {
		return "", false
	}

	if m := relReminderRe.FindStringSubmatch(clean); len(m) == 4 {
		num, ok := parseChineseNumber(m[1])
		if !ok || num <= 0 {
			return "", false
		}
		unit := m[2]
		mult := 1
		switch {
		case strings.HasPrefix(unit, "分"):
			mult = 60
		case strings.HasPrefix(unit, "小时"):
			mult = 3600
		}
		delaySec := num * mult
		if delaySec > 7*24*3600 {
			return "", false
		}
		content := strings.TrimSpace(m[3])
		if content == "" {
			return "", false
		}
		if _, err := store.CreateReminder(ctx, memory.Reminder{
			SpeakerID: speakerID,
			Content:   content,
			FireAt:    now.Add(time.Duration(delaySec) * time.Second),
		}); err != nil {
			return "", false
		}
		return fmt.Sprintf("好的，%s%s后提醒你%s。", m[1], unit, content), true
	}

	if listReminderRe.MatchString(clean) {
		items, err := store.ListReminders(ctx, speakerID, 5)
		if err != nil {
			return "", false
		}
		if len(items) == 0 {
			return "你现在没有待触发的提醒。", true
		}
		var b strings.Builder
		b.WriteString("你现在有")
		b.WriteString(strconv.Itoa(len(items)))
		b.WriteString("个提醒：")
		for i, r := range items {
			if i > 0 {
				b.WriteString("，")
			}
			b.WriteString(r.FireAt.Format("15点04分"))
			b.WriteString(r.Content)
		}
		b.WriteString("。")
		return b.String(), true
	}

	if m := cancelReminderRe.FindStringSubmatch(clean); len(m) == 2 {
		match := strings.TrimSpace(strings.TrimSuffix(m[1], "的"))
		n, err := store.CancelReminder(ctx, speakerID, 0, match)
		if err != nil {
			return "", false
		}
		if n == 0 {
			return "没找到匹配的提醒。", true
		}
		return fmt.Sprintf("好的，已取消%d个提醒。", n), true
	}

	return "", false
}

func parseChineseNumber(s string) (int, bool) {
	if v, err := strconv.Atoi(s); err == nil {
		return v, true
	}
	digits := map[rune]int{
		'零': 0, '一': 1, '二': 2, '两': 2, '三': 3,
		'四': 4, '五': 5, '六': 6, '七': 7, '八': 8, '九': 9,
	}
	total := 0
	curr := 0
	for _, r := range s {
		switch r {
		case '十':
			if curr == 0 {
				curr = 1
			}
			total += curr * 10
			curr = 0
		case '百':
			if curr == 0 {
				curr = 1
			}
			total += curr * 100
			curr = 0
		default:
			d, ok := digits[r]
			if !ok {
				return 0, false
			}
			curr = d
		}
	}
	return total + curr, true
}
