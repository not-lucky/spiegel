package lock_test

import (
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/lock"
)

func TestPathAndWorkspaceLocking(t *testing.T) {
	mgr := lock.New(80 * time.Millisecond)

	// Distinct paths can be locked concurrently
	u1, err := mgr.AcquirePath(t.Context(), "a.go")
	if err != nil {
		t.Fatal(err)
	}
	u2, err := mgr.AcquirePath(t.Context(), "b.go")
	if err != nil {
		t.Fatal(err)
	}

	// Same path times out with ErrLockContention
	if _, err := mgr.AcquirePath(t.Context(), "a.go"); !errors.Is(err, lock.ErrLockContention) {
		t.Fatalf("expected ErrLockContention on locked path, got %v", err)
	}

	// Workspace write lock blocks while path locks are held
	if _, err := mgr.AcquireWorkspaceWrite(t.Context()); !errors.Is(err, lock.ErrLockContention) {
		t.Fatalf("expected ErrLockContention for workspace write while readers active, got %v", err)
	}
	u1()
	u2()

	// Workspace write lock now succeeds and blocks path locks
	uw, err := mgr.AcquireWorkspaceWrite(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mgr.AcquirePath(t.Context(), "a.go"); !errors.Is(err, lock.ErrLockContention) {
		t.Fatalf("expected ErrLockContention on path while workspace write held, got %v", err)
	}
	uw()

	// Deadlock-free concurrent AcquireTwoPaths in opposite orders
	mgr2 := lock.New(2 * time.Second)
	var wg sync.WaitGroup
	for range 20 {
		wg.Go(func() {
			u, err := mgr2.AcquireTwoPaths(t.Context(), "alpha", "zeta")
			if err != nil {
				t.Errorf("AcquireTwoPaths(alpha,zeta): %v", err)
				return
			}
			u()
		})
		wg.Go(func() {
			u, err := mgr2.AcquireTwoPaths(t.Context(), "zeta", "alpha")
			if err != nil {
				t.Errorf("AcquireTwoPaths(zeta,alpha): %v", err)
				return
			}
			u()
		})
	}
	wg.Wait()
}
