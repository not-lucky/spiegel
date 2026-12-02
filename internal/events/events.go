// Package events implements a debounced filesystem change broadcaster and
// bounded-channel SSE hub (emitting event: resync on slow-client buffer overflow).
package events

import (
	"context"
	"encoding/json"
	"io/fs"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/spiegel-sync/spiegel/internal/ignore"
)

const (
	SubscriberBuffer = 64
	DefaultDebounce  = 150 * time.Millisecond
)

// Event represents a single SSE frame.
type Event struct {
	Type string // change, delete, resync, ttl_warning, paused, resumed
	Data string // JSON payload
}

type subscriber struct {
	ch chan Event
}

// Hub fans out debounced filesystem and lifecycle events to SSE subscribers.
type Hub struct {
	mu       sync.Mutex
	subs     map[*subscriber]struct{}
	debounce time.Duration

	pendingMu     sync.Mutex
	pendingChange map[string]struct{}
	pendingDelete map[string]struct{}
	flushTimer    *time.Timer
}

// NewHub creates a new SSE event hub.
func NewHub(debounce time.Duration) *Hub {
	if debounce <= 0 {
		debounce = DefaultDebounce
	}
	return &Hub{
		subs:          make(map[*subscriber]struct{}),
		debounce:      debounce,
		pendingChange: make(map[string]struct{}),
		pendingDelete: make(map[string]struct{}),
	}
}

// Subscribe registers a new SSE subscriber with a bounded 64-event channel.
func (h *Hub) Subscribe() (<-chan Event, func()) {
	sub := &subscriber{ch: make(chan Event, SubscriberBuffer)}
	h.mu.Lock()
	h.subs[sub] = struct{}{}
	h.mu.Unlock()

	return sub.ch, func() {
		h.mu.Lock()
		delete(h.subs, sub)
		h.mu.Unlock()
	}
}

// EmitChange queues a debounced file change path.
func (h *Hub) EmitChange(paths ...string) {
	if len(paths) == 0 {
		return
	}
	h.pendingMu.Lock()
	for _, p := range paths {
		h.pendingChange[p] = struct{}{}
		delete(h.pendingDelete, p)
	}
	h.scheduleFlushLocked()
	h.pendingMu.Unlock()
}

// EmitDelete queues a debounced file deletion path.
func (h *Hub) EmitDelete(paths ...string) {
	if len(paths) == 0 {
		return
	}
	h.pendingMu.Lock()
	for _, p := range paths {
		h.pendingDelete[p] = struct{}{}
		delete(h.pendingChange, p)
	}
	h.scheduleFlushLocked()
	h.pendingMu.Unlock()
}

func (h *Hub) scheduleFlushLocked() {
	if h.flushTimer != nil {
		return
	}
	h.flushTimer = time.AfterFunc(h.debounce, h.flushPending)
}

func (h *Hub) flushPending() {
	h.pendingMu.Lock()
	changes := make([]string, 0, len(h.pendingChange))
	for p := range h.pendingChange {
		changes = append(changes, p)
	}
	deletes := make([]string, 0, len(h.pendingDelete))
	for p := range h.pendingDelete {
		deletes = append(deletes, p)
	}
	clear(h.pendingChange)
	clear(h.pendingDelete)
	h.flushTimer = nil
	h.pendingMu.Unlock()

	now := time.Now().UTC().Format(time.RFC3339)
	if len(changes) > 0 {
		slices.Sort(changes)
		payload, _ := json.Marshal(map[string]any{"paths": changes, "timestamp": now})
		h.Broadcast(Event{Type: "change", Data: string(payload)})
	}
	if len(deletes) > 0 {
		slices.Sort(deletes)
		payload, _ := json.Marshal(map[string]any{"paths": deletes, "timestamp": now})
		h.Broadcast(Event{Type: "delete", Data: string(payload)})
	}
}

// BroadcastPaused emits event: paused or event: resumed.
func (h *Hub) BroadcastPaused(paused bool) {
	typ := "resumed"
	if paused {
		typ = "paused"
	}
	payload, _ := json.Marshal(map[string]any{"paused": paused})
	h.Broadcast(Event{Type: typ, Data: string(payload)})
}

// BroadcastTTLWarning emits event: ttl_warning.
func (h *Hub) BroadcastTTLWarning(remSeconds int64) {
	payload, _ := json.Marshal(map[string]any{"ttl_remaining_seconds": remSeconds})
	h.Broadcast(Event{Type: "ttl_warning", Data: string(payload)})
}

// Broadcast delivers ev to all subscribers. If a slow subscriber's bounded buffer overflows,
// its queued events are drained and replaced with a single `event: resync` frame.
func (h *Hub) Broadcast(ev Event) {
	h.mu.Lock()
	defer h.mu.Unlock()

	for sub := range h.subs {
		select {
		case sub.ch <- ev:
		default:
			// Slow client overflow: drain and send a single resync frame.
			for len(sub.ch) > 0 {
				select {
				case <-sub.ch:
				default:
				}
			}
			select {
			case sub.ch <- Event{Type: "resync", Data: `{"reason":"buffer_overflow"}`}:
			default:
			}
		}
	}
}

// SubscriberCount returns the current number of active SSE subscribers.
func (h *Hub) SubscriberCount() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}

type fileSig struct {
	size  int64
	mtime int64
}

// StartWatcher runs a lightweight background scanner while at least one SSE subscriber is active,
// emitting debounced change/delete events for local IDE edits without external C/OS watcher deps.
func (h *Hub) StartWatcher(ctx context.Context, rootDir string, matcher *ignore.Matcher, interval time.Duration) {
	if interval <= 0 {
		interval = 300 * time.Millisecond
	}
	go func() {
		ticker := time.NewTicker(interval)
		defer ticker.Stop()

		var snap map[string]fileSig
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				if h.SubscriberCount() == 0 {
					snap = nil
					continue
				}
				cur := scanSigs(rootDir, matcher)
				if snap == nil {
					snap = cur
					continue
				}
				var changed, deleted []string
				for p, sig := range cur {
					if prev, ok := snap[p]; !ok || prev != sig {
						changed = append(changed, p)
					}
				}
				for p := range snap {
					if _, ok := cur[p]; !ok {
						deleted = append(deleted, p)
					}
				}
				snap = cur
				if len(changed) > 0 {
					h.EmitChange(changed...)
				}
				if len(deleted) > 0 {
					h.EmitDelete(deleted...)
				}
			}
		}
	}()
}

func scanSigs(rootDir string, matcher *ignore.Matcher) map[string]fileSig {
	matcher.ReloadIfNeeded()
	out := make(map[string]fileSig)
	_ = filepath.WalkDir(rootDir, func(abs string, d fs.DirEntry, err error) error {
		if err != nil || abs == rootDir {
			return nil
		}
		rel, rerr := filepath.Rel(rootDir, abs)
		if rerr != nil {
			return nil
		}
		relSlash := filepath.ToSlash(rel)
		if d.Type()&fs.ModeSymlink != 0 {
			return nil
		}
		if d.IsDir() {
			if matcher.ShouldSkipDir(relSlash) {
				return filepath.SkipDir
			}
			return nil
		}
		if !d.Type().IsRegular() || matcher.IsIgnored(relSlash, false) {
			return nil
		}
		if info, ierr := d.Info(); ierr == nil {
			out[relSlash] = fileSig{size: info.Size(), mtime: info.ModTime().UnixNano()}
		}
		return nil
	})
	return out
}
