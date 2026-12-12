//go:build !race

package adapters

import (
	"strings"
	"testing"
	"time"
)

// Measure latency without race/atomic-coverage instrumentation. Functional
// counting remains in providers_test.go and runs under the race detector too.
func TestCountLatency(t *testing.T) {
	start := time.Now()
	sample := strings.Repeat("токен ", 100_000)
	n := Count(sample)
	if time.Since(start) > 50*time.Millisecond {
		t.Fatal("подсчёт 100 тысяч слов дольше 50 мс")
	}
	if n != 100_000 {
		t.Fatal(n)
	}
}
