package events_test

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/events"
	"github.com/spiegel-sync/spiegel/internal/ignore"
)

func TestEventHubDebounceAndWatcher(t *testing.T) {
	hub := events.NewHub(25 * time.Millisecond)
	ch, unsub := hub.Subscribe()
	defer unsub()

	// Rapid coalesced changes produce one change frame containing both paths
	hub.EmitChange("a.go")
	hub.EmitChange("b.go")
	hub.EmitChange("a.go")

	select {
	case ev := <-ch:
		if ev.Type != "change" || !strings.Contains(ev.Data, `"a.go"`) || !strings.Contains(ev.Data, `"b.go"`) {
			t.Fatalf("unexpected debounced event: %+v", ev)
		}
	case <-time.After(time.Second):
		t.Fatal("timed out waiting for debounced change event")
	}

	// Pause/resume and TTL warning broadcast
	hub.BroadcastPaused(true)
	hub.BroadcastTTLWarning(120)
	ev1 := <-ch
	ev2 := <-ch
	if ev1.Type != "paused" || ev2.Type != "ttl_warning" {
		t.Fatalf("unexpected broadcast events: %+v %+v", ev1, ev2)
	}

	// Live filesystem watcher detects local create and delete
	root := t.TempDir()
	matcher := ignore.New(ignore.Options{RootDir: root})
	hub2 := events.NewHub(20 * time.Millisecond)
	ch2, unsub2 := hub2.Subscribe()
	defer unsub2()
	hub2.StartWatcher(t.Context(), root, matcher, 30*time.Millisecond)

	// Wait for initial snapshot tick, then write a file
	time.Sleep(60 * time.Millisecond)
	_ = os.WriteFile(filepath.Join(root, "watched.txt"), []byte("hi"), 0o644)

	select {
	case ev := <-ch2:
		if ev.Type != "change" || !strings.Contains(ev.Data, "watched.txt") {
			t.Fatalf("unexpected watcher event: %+v", ev)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for watcher change event")
	}
}
