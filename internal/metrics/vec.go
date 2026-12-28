package metrics

import (
	"bytes"
	"fmt"
	"math"
	"slices"
	"sort"
	"sync"
)

// Counter is a counter family: one value per label set, which only goes
// up. A label set appears once it is first counted.
type Counter struct {
	desc
	mu     sync.Mutex
	series map[string]*counterSeries
}

type counterSeries struct {
	labelled
	v float64
}

// Counter registers a counter family with the given label names.
func (r *Registry) Counter(name, help string, labels ...string) *Counter {
	c := &Counter{desc: newDesc(name, help, "counter", labels), series: map[string]*counterSeries{}}
	r.register(c, name)
	return c
}

// Inc adds 1 to the series of labelValues.
func (c *Counter) Inc(labelValues ...string) { c.Add(1, labelValues...) }

// Add adds v to the series of labelValues. A negative v (or NaN) is
// ignored: counters only go up. The number of label values must match the
// family's label names.
func (c *Counter) Add(v float64, labelValues ...string) {
	pairs := c.mustPairs(labelValues)
	if !(v >= 0) {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	s := c.series[pairs]
	if s == nil {
		s = &counterSeries{labelled: labelled{values: slices.Clone(labelValues), pairs: pairs}}
		c.series[pairs] = s
	}
	s.v += v
}

func (c *Counter) write(b *bytes.Buffer) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.series) == 0 {
		return
	}
	c.header(b)
	for _, s := range sorted(c.series, func(s *counterSeries) []string { return s.values }) {
		sample(b, c.name, s.pairs, s.v)
	}
}

// Histogram is a histogram family with fixed buckets: per label set, the
// number of observations at or below each upper bound, their sum and
// count.
type Histogram struct {
	desc
	buckets []float64
	mu      sync.Mutex
	series  map[string]*histSeries
}

type histSeries struct {
	labelled
	counts []uint64 // per bucket, not cumulative; the last is above every bound
	sum    float64
}

// Histogram registers a histogram family. buckets are the upper bounds,
// ascending and finite; the +Inf bucket is implicit. The label name "le"
// is the bucket's own and cannot be used.
func (r *Registry) Histogram(name, help string, buckets []float64, labels ...string) *Histogram {
	if slices.Contains(labels, "le") {
		panic(fmt.Sprintf("metrics: %s: le is the bucket label of a histogram", name))
	}
	if len(buckets) == 0 {
		panic(fmt.Sprintf("metrics: %s: a histogram needs buckets", name))
	}
	prev := math.Inf(-1)
	for _, ub := range buckets {
		if math.IsInf(ub, 0) || math.IsNaN(ub) || ub <= prev {
			panic(fmt.Sprintf("metrics: %s: buckets must be finite and ascending: %v", name, buckets))
		}
		prev = ub
	}
	h := &Histogram{desc: newDesc(name, help, "histogram", labels), buckets: slices.Clone(buckets), series: map[string]*histSeries{}}
	r.register(h, name, name+"_bucket", name+"_sum", name+"_count")
	return h
}

// Observe records v in the series of labelValues. NaN and ±Inf are
// ignored: they would turn the series' sum, for good, into ±Inf or NaN.
func (h *Histogram) Observe(v float64, labelValues ...string) {
	pairs := h.mustPairs(labelValues)
	if math.IsNaN(v) || math.IsInf(v, 0) {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	s := h.series[pairs]
	if s == nil {
		s = &histSeries{labelled: labelled{values: slices.Clone(labelValues), pairs: pairs}, counts: make([]uint64, len(h.buckets)+1)}
		h.series[pairs] = s
	}
	s.counts[sort.SearchFloat64s(h.buckets, v)]++
	s.sum += v
}

func (h *Histogram) write(b *bytes.Buffer) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if len(h.series) == 0 {
		return
	}
	h.header(b)
	for _, s := range sorted(h.series, func(s *histSeries) []string { return s.values }) {
		prefix := s.pairs
		if prefix != "" {
			prefix += ","
		}
		var cum uint64
		for i, n := range s.counts {
			cum += n
			le := "+Inf"
			if i < len(h.buckets) {
				le = formatValue(h.buckets[i])
			}
			sample(b, h.name+"_bucket", prefix+`le="`+le+`"`, float64(cum))
		}
		sample(b, h.name+"_sum", s.pairs, s.sum)
		sample(b, h.name+"_count", s.pairs, float64(cum))
	}
}

// gaugeFunc is a gauge family whose samples are collected at scrape time.
type gaugeFunc struct {
	desc
	collect func(set func(value float64, labelValues ...string))
}

// GaugeFunc registers a gauge family whose samples collect reports when
// the registry is written: it calls set once per label set. A set with the
// wrong number of label values is dropped; for a label set given twice the
// last value wins. collect runs on the scraping goroutine and should be
// quick (cache anything slow).
func (r *Registry) GaugeFunc(name, help string, labels []string, collect func(set func(value float64, labelValues ...string))) {
	r.register(&gaugeFunc{desc: newDesc(name, help, "gauge", labels), collect: collect}, name)
}

type gaugeSample struct {
	labelled
	v float64
}

func (g *gaugeFunc) write(b *bytes.Buffer) {
	if g.collect == nil {
		return
	}
	got := map[string]*gaugeSample{}
	g.collect(func(v float64, values ...string) {
		if pairs, ok := g.pairs(values); ok {
			got[pairs] = &gaugeSample{labelled: labelled{values: slices.Clone(values), pairs: pairs}, v: v}
		}
	})
	if len(got) == 0 {
		return
	}
	g.header(b)
	for _, s := range sorted(got, func(s *gaugeSample) []string { return s.values }) {
		sample(b, g.name, s.pairs, s.v)
	}
}
