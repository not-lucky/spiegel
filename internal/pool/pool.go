// Package pool provides pooled I/O buffers, gzip writers, hashers, and bandwidth-limited streams
// to minimize GC pressure and allocations on hot request paths.
package pool

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"hash"
	"io"
	"sync"
	"time"
)

const CopyBufSize = 64 * 1024

var (
	copyBufPool = sync.Pool{
		New: func() any {
			b := make([]byte, CopyBufSize)
			return &b
		},
	}

	gzipWriterPool = sync.Pool{
		New: func() any {
			w, _ := gzip.NewWriterLevel(io.Discard, gzip.BestSpeed)
			return w
		},
	}

	sha256Pool = sync.Pool{
		New: func() any {
			return sha256.New()
		},
	}

	bytesBufPool = sync.Pool{
		New: func() any {
			return bytes.NewBuffer(make([]byte, 0, 8192))
		},
	}
)

// GetCopyBuf returns a 64KB byte slice pointer from the pool.
func GetCopyBuf() *[]byte {
	return copyBufPool.Get().(*[]byte)
}

// PutCopyBuf returns a 64KB byte slice pointer to the pool.
func PutCopyBuf(b *[]byte) {
	if b != nil && cap(*b) >= CopyBufSize {
		*b = (*b)[:CopyBufSize]
		copyBufPool.Put(b)
	}
}

// GetGzipWriter returns a pooled gzip.Writer reset to w.
func GetGzipWriter(w io.Writer) *gzip.Writer {
	gw := gzipWriterPool.Get().(*gzip.Writer)
	gw.Reset(w)
	return gw
}

// PutGzipWriter closes and returns a gzip.Writer to the pool.
func PutGzipWriter(gw *gzip.Writer) {
	if gw == nil {
		return
	}
	gw.Reset(io.Discard)
	gzipWriterPool.Put(gw)
}

// GetSHA256 returns a reset SHA-256 hasher from the pool.
func GetSHA256() hash.Hash {
	h := sha256Pool.Get().(hash.Hash)
	h.Reset()
	return h
}

// PutSHA256 returns a SHA-256 hasher to the pool.
func PutSHA256(h hash.Hash) {
	if h != nil {
		h.Reset()
		sha256Pool.Put(h)
	}
}

// GetBytesBuf returns a reset bytes.Buffer from the pool.
func GetBytesBuf() *bytes.Buffer {
	b := bytesBufPool.Get().(*bytes.Buffer)
	b.Reset()
	return b
}

// PutBytesBuf returns a bytes.Buffer to the pool unless oversized (>1MB).
func PutBytesBuf(b *bytes.Buffer) {
	if b != nil && b.Cap() <= 1<<20 {
		b.Reset()
		bytesBufPool.Put(b)
	}
}

// Copy streams src to dst using a pooled 64KB buffer.
func Copy(dst io.Writer, src io.Reader) (int64, error) {
	buf := GetCopyBuf()
	defer PutCopyBuf(buf)
	return io.CopyBuffer(dst, src, *buf)
}

// BandwidthLimiter implements an aggregate token-bucket rate limiter (bytes/sec).
// A nil limiter or rate <= 0 is unlimited.
type BandwidthLimiter struct {
	mu     sync.Mutex
	rate   float64 // bytes per second
	burst  float64
	tokens float64
	last   time.Time
}

// NewBandwidthLimiter creates a shared aggregate rate limiter. Returns nil if bytesPerSec <= 0.
func NewBandwidthLimiter(bytesPerSec int64) *BandwidthLimiter {
	if bytesPerSec <= 0 {
		return nil
	}
	burst := max(float64(bytesPerSec)/4, float64(CopyBufSize))
	return &BandwidthLimiter{
		rate:   float64(bytesPerSec),
		burst:  burst,
		tokens: burst,
		last:   time.Now(),
	}
}

// Wait blocks until n bytes are permitted or ctx is canceled.
func (l *BandwidthLimiter) Wait(ctx context.Context, n int) error {
	if l == nil || n <= 0 {
		return nil
	}
	for {
		l.mu.Lock()
		now := time.Now()
		elapsed := now.Sub(l.last).Seconds()
		if elapsed > 0 {
			l.tokens = min(l.burst, l.tokens+elapsed*l.rate)
			l.last = now
		}
		need := float64(n)
		if l.tokens >= need {
			l.tokens -= need
			l.mu.Unlock()
			return nil
		}
		deficit := need - l.tokens
		// Consume available tokens if partial chunk is larger than burst
		if need > l.burst {
			l.tokens -= need
			waitDur := time.Duration((deficit / l.rate) * float64(time.Second))
			l.mu.Unlock()
			return sleepCtx(ctx, waitDur)
		}
		waitDur := time.Duration((deficit / l.rate) * float64(time.Second))
		l.mu.Unlock()
		if waitDur < time.Millisecond {
			waitDur = time.Millisecond
		}
		if err := sleepCtx(ctx, waitDur); err != nil {
			return err
		}
	}
}

func sleepCtx(ctx context.Context, d time.Duration) error {
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-t.C:
		return nil
	}
}

// LimitedReader wraps an io.Reader with an optional BandwidthLimiter.
type LimitedReader struct {
	R   io.Reader
	Ctx context.Context
	Lim *BandwidthLimiter
}

func (lr *LimitedReader) Read(p []byte) (int, error) {
	n, err := lr.R.Read(p)
	if n > 0 && lr.Lim != nil {
		if werr := lr.Lim.Wait(lr.Ctx, n); werr != nil {
			return n, werr
		}
	}
	return n, err
}

// LimitedWriter wraps an io.Writer with an optional BandwidthLimiter.
type LimitedWriter struct {
	W   io.Writer
	Ctx context.Context
	Lim *BandwidthLimiter
}

func (lw *LimitedWriter) Write(p []byte) (int, error) {
	if len(p) > 0 && lw.Lim != nil {
		if err := lw.Lim.Wait(lw.Ctx, len(p)); err != nil {
			return 0, err
		}
	}
	return lw.W.Write(p)
}
