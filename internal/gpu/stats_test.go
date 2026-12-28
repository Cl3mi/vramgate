package gpu

import (
	"context"
	"errors"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

func TestParseStats(t *testing.T) {
	for _, tc := range []struct {
		out  string
		want Stats
	}{
		{"6, 50.78, 41.35, 931, 6144\n", Stats{
			UtilizationPercent: Reading{6, true}, TemperatureC: Reading{50.78, true}, PowerW: Reading{41.35, true},
			MemoryUsedMiB: Reading{931, true}, MemoryTotalMiB: Reading{6144, true},
		}},
		// Boards without power or temperature sensors answer [N/A] or
		// [Not Supported]: those figures are left out, not reported as 0.
		{"[N/A], [Not Supported], [N/A], 0, 81920\n", Stats{MemoryUsedMiB: Reading{0, true}, MemoryTotalMiB: Reading{81920, true}}},
	} {
		got, err := parseStats(tc.out)
		if err != nil || got != tc.want {
			t.Errorf("parseStats(%q) = %+v, %v; want %+v", tc.out, got, err, tc.want)
		}
	}
	for _, bad := range []string{"", "1, 2, 3, 4\n", "1, 2, 3, 4, 5, 6\n", "x, 2, 3, 4, 5\n", "1, 2, 3, 4, \n"} {
		if _, err := parseStats(bad); err == nil {
			t.Errorf("parseStats(%q): no error", bad)
		}
	}
}

func TestStatsQuery(t *testing.T) {
	path, argsFile := fakeSMI(t, "12, 40, 30.5, 1000, 6144\\n")
	got, err := NvidiaSMI{Path: path, Index: 3}.Stats(context.Background())
	if err != nil || got.PowerW != (Reading{30.5, true}) {
		t.Fatalf("Stats = %+v, %v", got, err)
	}
	args, _ := os.ReadFile(argsFile)
	if !strings.Contains(string(args), "-i 3 --format=csv,noheader,nounits --query-gpu=utilization.gpu,temperature.gpu,power.draw,memory.used,memory.total") {
		t.Fatalf("args = %q", args)
	}
}

type countingReader struct {
	mu    sync.Mutex
	calls int
	err   error
	delay time.Duration
}

func (c *countingReader) Stats(ctx context.Context) (Stats, error) {
	c.mu.Lock()
	c.calls++
	n, err := c.calls, c.err
	c.mu.Unlock()
	select {
	case <-time.After(c.delay):
	case <-ctx.Done():
		return Stats{}, ctx.Err()
	}
	return Stats{UtilizationPercent: Reading{float64(n), true}}, err
}

func (c *countingReader) count() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
}

func TestStatsCache(t *testing.T) {
	now := time.Unix(1000, 0)
	r := &countingReader{}
	c := &StatsCache{Reader: r, TTL: 5 * time.Second, Timeout: time.Second, Now: func() time.Time { return now }}
	for range 3 {
		if s, err := c.Get(); err != nil || s.UtilizationPercent.Value != 1 {
			t.Fatalf("Get = %+v, %v", s, err)
		}
	}
	now = now.Add(5 * time.Second)
	if s, _ := c.Get(); s.UtilizationPercent.Value != 2 || r.count() != 2 {
		t.Fatalf("after the TTL: %+v, %d reads", s, r.count())
	}
	// A failure is cached as well: a wedged GPU is not asked again at once.
	r.mu.Lock()
	r.err = errors.New("nvidia-smi: GPU is lost")
	r.mu.Unlock()
	now = now.Add(5 * time.Second)
	if _, err := c.Get(); err == nil {
		t.Fatal("no error")
	}
	if _, err := c.Get(); err == nil || r.count() != 3 {
		t.Fatalf("cached failure: %v, %d reads", err, r.count())
	}
}

func TestStatsCacheTimeoutAndSharing(t *testing.T) {
	r := &countingReader{delay: time.Minute}
	c := &StatsCache{Reader: r, TTL: time.Minute, Timeout: 50 * time.Millisecond}
	began := time.Now()
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := c.Get(); !errors.Is(err, context.DeadlineExceeded) {
				t.Errorf("err = %v, want the timeout", err)
			}
		})
	}
	wg.Wait()
	if time.Since(began) > 5*time.Second || r.count() != 1 {
		t.Fatalf("%v and %d reads: concurrent scrapes must share one bounded read", time.Since(began), r.count())
	}
}
