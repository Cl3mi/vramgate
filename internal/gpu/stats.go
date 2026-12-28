package gpu

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Reading is one figure of Stats. OK is false when nvidia-smi does not
// report it ([N/A] or [Not Supported], as on boards without a power or
// temperature sensor), so that it is left out rather than shown as 0.
type Reading struct {
	Value float64
	OK    bool
}

// Stats are the live figures of a GPU, for the metrics.
type Stats struct {
	UtilizationPercent Reading
	TemperatureC       Reading
	PowerW             Reading
	MemoryUsedMiB      Reading
	MemoryTotalMiB     Reading
}

// statsQuery is the field list of Stats, in the order of its fields.
const statsQuery = "utilization.gpu,temperature.gpu,power.draw,memory.used,memory.total"

// StatsReader reads a GPU's Stats.
type StatsReader interface {
	Stats(ctx context.Context) (Stats, error)
}

var _ StatsReader = NvidiaSMI{}

// Stats reads the utilisation, temperature, power draw and memory of GPU
// Index.
func (n NvidiaSMI) Stats(ctx context.Context) (Stats, error) {
	out, err := n.query(ctx, "--query-gpu="+statsQuery)
	if err != nil {
		return Stats{}, err
	}
	return parseStats(out)
}

// parseStats parses one line of the five statsQuery fields. A field in
// brackets is a figure the board does not report.
func parseStats(out string) (Stats, error) {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	fields := strings.Split(line, ",")
	var s Stats
	dst := []*Reading{&s.UtilizationPercent, &s.TemperatureC, &s.PowerW, &s.MemoryUsedMiB, &s.MemoryTotalMiB}
	if len(fields) != len(dst) {
		return Stats{}, fmt.Errorf("nvidia-smi: unexpected %s line %q", statsQuery, line)
	}
	for i, f := range fields {
		f = strings.TrimSpace(f)
		if strings.HasPrefix(f, "[") {
			continue
		}
		v, err := strconv.ParseFloat(f, 64)
		if err != nil {
			return Stats{}, fmt.Errorf("nvidia-smi: unexpected %s line %q", statsQuery, line)
		}
		*dst[i] = Reading{Value: v, OK: true}
	}
	return s, nil
}

// StatsCache reads Stats at most once per TTL, each read bounded by
// Timeout, so that scrapes do not run nvidia-smi every time. Concurrent
// callers share one read, and a failed read is kept for the TTL too: a
// wedged GPU is not asked again at once.
type StatsCache struct {
	Reader  StatsReader
	TTL     time.Duration
	Timeout time.Duration
	Now     func() time.Time // default time.Now

	mu    sync.Mutex
	at    time.Time
	stats Stats
	err   error
}

// Get returns the cached Stats, reading them first if they are older than
// the TTL.
func (c *StatsCache) Get() (Stats, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	now := time.Now
	if c.Now != nil {
		now = c.Now
	}
	if !c.at.IsZero() && now().Sub(c.at) < c.TTL {
		return c.stats, c.err
	}
	ctx, cancel := context.WithTimeout(context.Background(), c.Timeout)
	defer cancel()
	c.stats, c.err = c.Reader.Stats(ctx)
	c.at = now()
	return c.stats, c.err
}
