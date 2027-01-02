// Package bench measures a running gateway through its API and admin socket
// and reports the figures as JSON and Markdown.
package bench

import (
	"bufio"
	"errors"
	"io"
	"math"
	"regexp"
	"slices"
	"strconv"
)

// Summary is the distribution of one figure over its runs.
type Summary struct {
	Runs int     `json:"runs"`
	P50  float64 `json:"p50"`
	P95  float64 `json:"p95"`
	Min  float64 `json:"min"`
	Max  float64 `json:"max"`
}

// Summarize returns the nearest-rank percentiles of xs, without changing xs.
// An empty xs gives a zero Summary.
func Summarize(xs []float64) Summary {
	if len(xs) == 0 {
		return Summary{}
	}
	s := slices.Clone(xs)
	slices.Sort(s)
	rank := func(p float64) float64 {
		i := int(math.Ceil(p/100*float64(len(s)))) - 1
		return s[max(i, 0)]
	}
	return Summary{Runs: len(s), P50: rank(50), P95: rank(95), Min: s[0], Max: s[len(s)-1]}
}

// benchLine is one line of `go test -bench GatewayOverhead` output.
var benchLine = regexp.MustCompile(`^BenchmarkGatewayOverhead/(direct|gateway)(?:-\d+)?\s+\d+\s+([0-9.]+) ns/op`)

// ParseOverhead reads `go test -bench GatewayOverhead` output and returns
// the per-request times straight to the runtime and through the gateway,
// in µs. They are measured in-process, and the results say so.
func ParseOverhead(r io.Reader) ([]Result, error) {
	samples := map[string][]float64{}
	sc := bufio.NewScanner(r)
	for sc.Scan() {
		m := benchLine.FindStringSubmatch(sc.Text())
		if m == nil {
			continue
		}
		ns, err := strconv.ParseFloat(m[2], 64)
		if err != nil {
			return nil, err
		}
		samples[m[1]] = append(samples[m[1]], ns/1000)
	}
	if err := sc.Err(); err != nil {
		return nil, err
	}
	if len(samples["direct"]) == 0 || len(samples["gateway"]) == 0 {
		return nil, errors.New("overhead: no BenchmarkGatewayOverhead/direct and /gateway lines (the output of go test -bench GatewayOverhead)")
	}
	var out []Result
	for _, path := range []string{"direct", "gateway"} {
		out = append(out, Result{Name: "overhead_" + path, Unit: "µs", Summary: Summarize(samples[path]), Note: "in-process"})
	}
	return out, nil
}
