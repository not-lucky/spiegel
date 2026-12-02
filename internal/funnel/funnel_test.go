package funnel_test

import (
	"strings"
	"testing"

	"github.com/spiegel-sync/spiegel/internal/funnel"
)

func TestRenderCompactMatrixDeterministic(t *testing.T) {
	m1 := funnel.RenderCompactMatrix("https://devbox.ts.net")
	m2 := funnel.RenderCompactMatrix("https://devbox.ts.net")
	m3 := funnel.RenderCompactMatrix("https://other.ts.net")
	if m1 != m2 {
		t.Fatal("RenderCompactMatrix not deterministic")
	}
	if m1 == m3 {
		t.Fatal("distinct URLs produced identical matrix")
	}
	if !strings.Contains(m1, "█") {
		t.Fatal("expected ANSI block characters in matrix")
	}
}
