package pool_test

import (
	"bytes"
	"compress/gzip"
	"context"
	"encoding/hex"
	"io"
	"strings"
	"testing"

	"github.com/spiegel-sync/spiegel/internal/pool"
)

func TestPoolsAndBandwidthLimiter(t *testing.T) {
	// Pooled copy + sha256
	h := pool.GetSHA256()
	var dst bytes.Buffer
	n, err := pool.Copy(io.MultiWriter(&dst, h), strings.NewReader("spiegel-fast"))
	if err != nil || n != 12 || dst.String() != "spiegel-fast" {
		t.Fatalf("pool.Copy failed: n=%d err=%v", n, err)
	}
	sum := hex.EncodeToString(h.Sum(nil))
	pool.PutSHA256(h)
	if len(sum) != 64 {
		t.Fatalf("invalid sha256 length: %d", len(sum))
	}

	// Pooled gzip writer
	buf := pool.GetBytesBuf()
	gw := pool.GetGzipWriter(buf)
	_, _ = gw.Write([]byte("compressed payload"))
	_ = gw.Close()
	pool.PutGzipWriter(gw)
	gr, err := gzip.NewReader(bytes.NewReader(buf.Bytes()))
	if err != nil {
		t.Fatal(err)
	}
	out, _ := io.ReadAll(gr)
	_ = gr.Close()
	pool.PutBytesBuf(buf)
	if string(out) != "compressed payload" {
		t.Fatalf("gzip round-trip mismatch: %q", string(out))
	}

	// BandwidthLimiter respects context cancellation
	lim := pool.NewBandwidthLimiter(1024)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	// Request larger than burst with already-canceled context fails immediately
	if err := lim.Wait(ctx, 200000); err == nil {
		t.Fatal("expected Wait to fail on canceled context")
	}
}
