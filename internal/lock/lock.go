// Package lock implements workspace-wide RWLock and per-path ref-counted locks
// with a bounded 10-second acquisition timeout (409 LOCK_CONTENTION).
package lock

import (
	"context"
	"errors"
	"sync"
	"time"
)

const DefaultTimeout = 10 * time.Second

var ErrLockContention = errors.New("lock contention: timed out waiting for lock")

type pathEntry struct {
	ch   chan struct{}
	refs int
}

// Manager coordinates workspace-wide exclusive commits and per-path single-file writes.
type Manager struct {
	timeout time.Duration

	wsMu      sync.Mutex
	wsReaders int
	wsWriter  bool
	wsCond    chan struct{} // closed and replaced on every state change

	pathMu sync.Mutex
	paths  map[string]*pathEntry
}

// New creates a lock Manager with the given timeout (defaults to 10s).
func New(timeout time.Duration) *Manager {
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	return &Manager{
		timeout: timeout,
		wsCond:  make(chan struct{}),
		paths:   make(map[string]*pathEntry),
	}
}

// AcquireWorkspaceWrite acquires the exclusive workspace lock (for POST /archive, POST /patch).
func (m *Manager) AcquireWorkspaceWrite(ctx context.Context) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()

	for {
		m.wsMu.Lock()
		if !m.wsWriter && m.wsReaders == 0 {
			m.wsWriter = true
			m.wsMu.Unlock()
			return m.releaseWorkspaceWrite, nil
		}
		ch := m.wsCond
		m.wsMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return nil, ErrLockContention
		}
	}
}

func (m *Manager) releaseWorkspaceWrite() {
	m.wsMu.Lock()
	m.wsWriter = false
	close(m.wsCond)
	m.wsCond = make(chan struct{})
	m.wsMu.Unlock()
}

func (m *Manager) acquireWorkspaceRead(ctx context.Context) error {
	for {
		m.wsMu.Lock()
		if !m.wsWriter {
			m.wsReaders++
			m.wsMu.Unlock()
			return nil
		}
		ch := m.wsCond
		m.wsMu.Unlock()

		select {
		case <-ch:
		case <-ctx.Done():
			return ErrLockContention
		}
	}
}

func (m *Manager) releaseWorkspaceRead() {
	m.wsMu.Lock()
	m.wsReaders--
	if m.wsReaders == 0 {
		close(m.wsCond)
		m.wsCond = make(chan struct{})
	}
	m.wsMu.Unlock()
}

// AcquirePath acquires a shared workspace read hold plus an exclusive per-path lock.
func (m *Manager) AcquirePath(ctx context.Context, relPath string) (func(), error) {
	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()

	if err := m.acquireWorkspaceRead(ctx); err != nil {
		return nil, err
	}
	unlockPath, err := m.lockSinglePath(ctx, relPath)
	if err != nil {
		m.releaseWorkspaceRead()
		return nil, err
	}
	return func() {
		unlockPath()
		m.releaseWorkspaceRead()
	}, nil
}

// AcquireTwoPaths acquires locks on pathA and pathB in lexicographical order (deadlock-free).
func (m *Manager) AcquireTwoPaths(ctx context.Context, pathA, pathB string) (func(), error) {
	if pathA == pathB {
		return m.AcquirePath(ctx, pathA)
	}
	first, second := pathA, pathB
	if second < first {
		first, second = second, first
	}

	ctx, cancel := context.WithTimeout(ctx, m.timeout)
	defer cancel()

	if err := m.acquireWorkspaceRead(ctx); err != nil {
		return nil, err
	}
	u1, err := m.lockSinglePath(ctx, first)
	if err != nil {
		m.releaseWorkspaceRead()
		return nil, err
	}
	u2, err := m.lockSinglePath(ctx, second)
	if err != nil {
		u1()
		m.releaseWorkspaceRead()
		return nil, err
	}
	return func() {
		u2()
		u1()
		m.releaseWorkspaceRead()
	}, nil
}

func (m *Manager) lockSinglePath(ctx context.Context, relPath string) (func(), error) {
	m.pathMu.Lock()
	pe, ok := m.paths[relPath]
	if !ok {
		pe = &pathEntry{ch: make(chan struct{}, 1)}
		m.paths[relPath] = pe
	}
	pe.refs++
	m.pathMu.Unlock()

	select {
	case pe.ch <- struct{}{}:
		return func() {
			<-pe.ch
			m.pathMu.Lock()
			pe.refs--
			if pe.refs == 0 {
				delete(m.paths, relPath)
			}
			m.pathMu.Unlock()
		}, nil
	case <-ctx.Done():
		m.pathMu.Lock()
		pe.refs--
		if pe.refs == 0 {
			delete(m.paths, relPath)
		}
		m.pathMu.Unlock()
		return nil, ErrLockContention
	}
}
