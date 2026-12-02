// Package idempotency implements a bounded O(1) LRU cache with 10-minute monotonic TTL
// for safe mutating request replays via Idempotency-Key.
package idempotency

import (
	"container/list"
	"net/http"
	"sync"
	"time"
)

const (
	DefaultMaxEntries = 1024
	DefaultTTL        = 10 * time.Minute
)

// Entry stores a cached mutating HTTP response.
type Entry struct {
	Key           string
	RequestSHA256 string
	Status        int
	Headers       http.Header
	Body          []byte
	ExpiresAt     time.Time
}

// Cache is a thread-safe bounded LRU cache with TTL expiry.
type Cache struct {
	mu      sync.Mutex
	maxSize int
	ttl     time.Duration
	ll      *list.List
	items   map[string]*list.Element
}

// New creates a new bounded idempotency cache.
func New(maxSize int, ttl time.Duration) *Cache {
	if maxSize <= 0 {
		maxSize = DefaultMaxEntries
	}
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Cache{
		maxSize: maxSize,
		ttl:     ttl,
		ll:      list.New(),
		items:   make(map[string]*list.Element, min(maxSize, 128)),
	}
}

// ValidateKey checks that Idempotency-Key is 1-128 printable ASCII chars.
func ValidateKey(k string) bool {
	if len(k) == 0 || len(k) > 128 {
		return false
	}
	for i := range len(k) {
		if k[i] < 0x21 || k[i] > 0x7e {
			return false
		}
	}
	return true
}

// LookupResult describes the outcome of checking an idempotency key.
type LookupResult int

const (
	Miss LookupResult = iota
	Hit
	Conflict
)

// Get looks up (project, method, path, key) and compares reqSHA256.
func (c *Cache) Get(project, method, path, key, reqSHA256 string) (*Entry, LookupResult) {
	composite := project + "\x00" + method + "\x00" + path + "\x00" + key
	c.mu.Lock()
	defer c.mu.Unlock()

	elem, ok := c.items[composite]
	if !ok {
		return nil, Miss
	}
	e := elem.Value.(*Entry)
	if time.Now().After(e.ExpiresAt) {
		c.ll.Remove(elem)
		delete(c.items, composite)
		return nil, Miss
	}
	c.ll.MoveToFront(elem)
	if e.RequestSHA256 != reqSHA256 {
		return nil, Conflict
	}
	return e, Hit
}

// Put stores a completed 2xx response in the cache.
func (c *Cache) Put(project, method, path, key, reqSHA256 string, status int, headers http.Header, body []byte) {
	composite := project + "\x00" + method + "\x00" + path + "\x00" + key
	hdrCopy := make(http.Header, len(headers))
	for k, v := range headers {
		hdrCopy[k] = append([]string(nil), v...)
	}
	bodyCopy := append([]byte(nil), body...)

	e := &Entry{
		Key:           composite,
		RequestSHA256: reqSHA256,
		Status:        status,
		Headers:       hdrCopy,
		Body:          bodyCopy,
		ExpiresAt:     time.Now().Add(c.ttl),
	}

	c.mu.Lock()
	defer c.mu.Unlock()

	if elem, ok := c.items[composite]; ok {
		elem.Value = e
		c.ll.MoveToFront(elem)
		return
	}
	elem := c.ll.PushFront(e)
	c.items[composite] = elem
	for c.ll.Len() > c.maxSize {
		back := c.ll.Back()
		if back == nil {
			break
		}
		old := back.Value.(*Entry)
		c.ll.Remove(back)
		delete(c.items, old.Key)
	}
}
