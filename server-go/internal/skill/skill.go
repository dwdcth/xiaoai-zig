package skill

import (
	"context"
	"log"
	"sort"
	"sync"

	"yinxiang/server-go/internal/device"
	"yinxiang/server-go/internal/gateway"
)

const defaultSkillPriority = 50

// Skill defines a pluggable conversational or control capability attached to a device Session.
// Returning handled=true from OnEvent suppresses lower-priority skills for that event.
type Skill interface {
	Name() string
	OnEvent(ctx context.Context, sess *device.Session, event gateway.Event) (handled bool, err error)
	Stop()
}

// PrioritySkill is optionally implemented to declare event dispatch order (smaller runs first).
// Skills that do not implement it default to priority 50; registration order breaks ties.
type PrioritySkill interface {
	Priority() int
}

// LifecycleSkill is optionally implemented by skills that manage background resources.
type LifecycleSkill interface {
	Start(ctx context.Context) error
	Shutdown() error
}

// ConfigReloadSkill is optionally implemented by skills that support hot-reloading gateway.Config.
type ConfigReloadSkill interface {
	ReloadConfig(cfg *gateway.Config) error
}

// StreamSkill is optionally implemented by skills that consume binary audio Stream frames.
// Skills that do not implement StreamSkill are never invoked during high-frequency audio streaming.
type StreamSkill interface {
	OnStream(ctx context.Context, sess *device.Session, stream gateway.Stream) error
}

// StreamTagFilter may be implemented alongside StreamSkill to subscribe only to matching stream tags.
type StreamTagFilter interface {
	StreamTags() []string
}

type streamEntry struct {
	skill StreamSkill
	tags  map[string]struct{} // nil means subscribe to all tags
}

// Router dispatches device events by priority (short-circuiting when a skill reports handled=true)
// and delivers binary streams exclusively to skills implementing StreamSkill.
type Router struct {
	mu            sync.RWMutex
	skills        []Skill
	streamEntries []streamEntry
	cfgFn         func() *gateway.Config
}

// SetConfigGetter supplies the active gateway.Config snapshot for router-level event guards.
func (r *Router) SetConfigGetter(fn func() *gateway.Config) {
	r.mu.Lock()
	r.cfgFn = fn
	r.mu.Unlock()
}

// NewRouter creates a Router with optional initial skills.
func NewRouter(skills ...Skill) *Router {
	r := &Router{}
	for _, s := range skills {
		r.Register(s)
	}
	return r
}

func skillPriority(s Skill) int {
	if p, ok := s.(PrioritySkill); ok {
		return p.Priority()
	}
	return defaultSkillPriority
}

// Register appends a skill to the router and keeps skills stably sorted by ascending priority.
func (r *Router) Register(s Skill) {
	if s == nil {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.skills = append(r.skills, s)
	sort.SliceStable(r.skills, func(i, j int) bool {
		return skillPriority(r.skills[i]) < skillPriority(r.skills[j])
	})
	if ss, ok := s.(StreamSkill); ok {
		var tagSet map[string]struct{}
		if tf, ok := s.(StreamTagFilter); ok {
			tags := tf.StreamTags()
			if len(tags) > 0 {
				tagSet = make(map[string]struct{}, len(tags))
				for _, t := range tags {
					tagSet[t] = struct{}{}
				}
			}
		}
		r.streamEntries = append(r.streamEntries, streamEntry{skill: ss, tags: tagSet})
	}
}

// Attach wires the router into sess's event and stream bridges.
func (r *Router) Attach(sess *device.Session) {
	sess.OnEvent(func(event gateway.Event) error {
		return r.DispatchEvent(context.Background(), sess, event)
	})
	sess.OnStream(func(stream gateway.Stream) error {
		return r.DispatchStream(context.Background(), sess, stream)
	})
}

// StartAll invokes Start(ctx) on every registered LifecycleSkill in priority order.
func (r *Router) StartAll(ctx context.Context) error {
	r.mu.RLock()
	skills := append([]Skill(nil), r.skills...)
	r.mu.RUnlock()

	for _, s := range skills {
		if ls, ok := s.(LifecycleSkill); ok {
			if err := ls.Start(ctx); err != nil {
				return err
			}
		}
	}
	return nil
}

// ShutdownAll invokes Shutdown() on every registered LifecycleSkill in reverse priority order.
func (r *Router) ShutdownAll() error {
	r.mu.RLock()
	skills := append([]Skill(nil), r.skills...)
	r.mu.RUnlock()

	var firstErr error
	for i := len(skills) - 1; i >= 0; i-- {
		if ls, ok := skills[i].(LifecycleSkill); ok {
			if err := ls.Shutdown(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
	}
	return firstErr
}

// ReloadConfig invokes ReloadConfig(cfg) on every registered ConfigReloadSkill in priority order.
func (r *Router) ReloadConfig(cfg *gateway.Config) error {
	if cfg == nil {
		return nil
	}
	r.mu.RLock()
	skills := append([]Skill(nil), r.skills...)
	r.mu.RUnlock()

	for _, s := range skills {
		if rs, ok := s.(ConfigReloadSkill); ok {
			if err := rs.ReloadConfig(cfg); err != nil {
				return err
			}
		}
	}
	return nil
}

// DispatchEvent delivers event to registered skills in priority order.
// Delivery stops as soon as a skill returns handled=true.
func (r *Router) DispatchEvent(ctx context.Context, sess *device.Session, event gateway.Event) error {
	r.mu.RLock()
	skills := append([]Skill(nil), r.skills...)
	cfgFn := r.cfgFn
	r.mu.RUnlock()

	if event.Event == "instruction" && event.Data != nil && cfgFn != nil {
		if cfg := cfgFn(); cfg != nil && cfg.ASR.Enabled && cfg.ASR.ShouldIgnoreFirmwareInstructions() {
			ev := device.ParseInstructionEvent(*event.Data)
			if ev.Source != "asr" {
				log.Printf("🔇 [router] ignored firmware instruction (source=%q): %q", ev.Source, ev.Text)
				return nil
			}
		}
	}

	var firstErr error
	for _, s := range skills {
		handled, err := s.OnEvent(ctx, sess, event)
		if err != nil && firstErr == nil {
			firstErr = err
		}
		if handled {
			break
		}
	}
	return firstErr
}

// DispatchStream delivers stream only to registered StreamSkill subscribers matching stream.Tag.
func (r *Router) DispatchStream(ctx context.Context, sess *device.Session, stream gateway.Stream) error {
	r.mu.RLock()
	if len(r.streamEntries) == 0 {
		r.mu.RUnlock()
		return nil
	}
	entries := append([]streamEntry(nil), r.streamEntries...)
	r.mu.RUnlock()

	var firstErr error
	for _, entry := range entries {
		if entry.tags != nil {
			if _, ok := entry.tags[stream.Tag]; !ok {
				continue
			}
		}
		if err := entry.skill.OnStream(ctx, sess, stream); err != nil && firstErr == nil {
			firstErr = err
		}
	}
	return firstErr
}

// StopAll cancels active work in all registered skills.
func (r *Router) StopAll() {
	r.mu.RLock()
	skills := append([]Skill(nil), r.skills...)
	r.mu.RUnlock()

	for _, s := range skills {
		s.Stop()
	}
}

// Names returns the names of all registered skills in dispatch order.
func (r *Router) Names() []string {
	r.mu.RLock()
	defer r.mu.RUnlock()
	names := make([]string, 0, len(r.skills))
	for _, s := range r.skills {
		names = append(names, s.Name())
	}
	return names
}
