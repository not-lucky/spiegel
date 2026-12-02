package idempotency_test

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/spiegel-sync/spiegel/internal/idempotency"
)

func TestIdempotencyLRUAndConflict(t *testing.T) {
	if !idempotency.ValidateKey("req-abc_123") {
		t.Fatal("valid key rejected")
	}
	for _, bad := range []string{"", "has space", "ctrl\x01", strings.Repeat("x", 129)} {
		if idempotency.ValidateKey(bad) {
			t.Fatalf("invalid key %q accepted", bad)
		}
	}

	c := idempotency.New(2, 50*time.Millisecond)
	if _, res := c.Get("p", "PUT", "a.go", "k1", "sha1"); res != idempotency.Miss {
		t.Fatalf("expected Miss, got %v", res)
	}

	c.Put("p", "PUT", "a.go", "k1", "sha1", http.StatusCreated, http.Header{"ETag": []string{`"sha1"`}}, []byte(`{"ok":true}`))

	e, res := c.Get("p", "PUT", "a.go", "k1", "sha1")
	if res != idempotency.Hit || e.Status != http.StatusCreated || string(e.Body) != `{"ok":true}` {
		t.Fatalf("expected Hit, got res=%v entry=%+v", res, e)
	}
	if _, res := c.Get("p", "PUT", "a.go", "k1", "different_sha"); res != idempotency.Conflict {
		t.Fatalf("expected Conflict on different payload hash, got %v", res)
	}

	// LRU eviction with maxSize=2: adding k2 and k3 evicts k1
	c.Put("p", "PUT", "b.go", "k2", "sha2", http.StatusOK, nil, nil)
	c.Put("p", "PUT", "c.go", "k3", "sha3", http.StatusOK, nil, nil)
	if _, res := c.Get("p", "PUT", "a.go", "k1", "sha1"); res != idempotency.Miss {
		t.Fatalf("expected k1 to be evicted, got %v", res)
	}

	// TTL expiration
	time.Sleep(60 * time.Millisecond)
	if _, res := c.Get("p", "PUT", "c.go", "k3", "sha3"); res != idempotency.Miss {
		t.Fatalf("expected k3 to expire after TTL, got %v", res)
	}
}
