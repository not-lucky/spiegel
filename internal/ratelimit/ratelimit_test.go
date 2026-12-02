package ratelimit_test

import (
	"fmt"
	"net/http/httptest"
	"testing"

	"github.com/spiegel-sync/spiegel/internal/ratelimit"
)

func TestClientIPAndDualBucketLimiting(t *testing.T) {
	req := httptest.NewRequest("GET", "/health", nil)
	req.RemoteAddr = "127.0.0.1:54321"
	req.Header.Set("X-Forwarded-For", "1.2.3.4, 198.51.100.9")
	if got := ratelimit.ClientIP(req); got != "198.51.100.9" {
		t.Fatalf("ClientIP rightmost XFF: got %q, want 198.51.100.9", got)
	}

	lim := ratelimit.New()
	ip := "203.0.113.10"
	for range 5 {
		lim.RecordFailure(ip)
	}
	if ok, retry := lim.Check(ip); ok || retry < 1 {
		t.Fatalf("expected IP to be blocked after 5 consecutive failures: ok=%v retry=%d", ok, retry)
	}

	// RecordSuccess clears consecutive backoff
	lim.RecordSuccess(ip)
	if ok, _ := lim.Check(ip); !ok {
		t.Fatal("expected RecordSuccess to clear consecutive backoff")
	}

	// Global bucket trips at 60 failures across distinct IPs
	lim2 := ratelimit.New()
	for i := range 60 {
		lim2.RecordFailure(fmt.Sprintf("10.0.%d.%d", i/250, i%250))
	}
	if ok, retry := lim2.Check("10.99.99.99"); ok || retry < 1 {
		t.Fatalf("expected global bucket to throttle brand-new IP: ok=%v retry=%d", ok, retry)
	}
}
