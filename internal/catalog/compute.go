package catalog

import (
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// ComputeCap is a CUDA compute capability, such as 7.5 (Turing) or 12.0
// (Blackwell workstation GPUs).
type ComputeCap struct{ Major, Minor int }

// ParseComputeCap parses "<major>.<minor>", as nvidia-smi reports it.
func ParseComputeCap(s string) (ComputeCap, error) {
	major, minor, ok := strings.Cut(s, ".")
	a, errA := strconv.Atoi(major)
	b, errB := strconv.Atoi(minor)
	c := ComputeCap{a, b}
	if !ok || errA != nil || errB != nil || a < 0 || b < 0 || c.String() != s {
		return ComputeCap{}, fmt.Errorf("compute capability %q: want <major>.<minor>, such as 7.5 or 12.0", s)
	}
	return c, nil
}

func (c ComputeCap) String() string { return strconv.Itoa(c.Major) + "." + strconv.Itoa(c.Minor) }

// Less orders compute capabilities by major, then minor version.
func (c ComputeCap) Less(o ComputeCap) bool {
	return c.Major < o.Major || c.Major == o.Major && c.Minor < o.Minor
}

// ComputeRange is the compute capabilities a catalog entry runs on: one
// ("7.5"), an inclusive range ("7.5-12.0") or a minimum ("8.9+").
type ComputeRange struct {
	Min, Max ComputeCap
	// AtLeast is a range without an upper bound; Max is unused.
	AtLeast bool
}

// ParseComputeRange parses the catalog's compute syntax.
func ParseComputeRange(s string) (ComputeRange, error) {
	bad := func(err error) (ComputeRange, error) {
		return ComputeRange{}, fmt.Errorf("%q: want X.Y, X.Y-A.B or X.Y+ (%w)", s, err)
	}
	if lo, ok := strings.CutSuffix(s, "+"); ok {
		c, err := ParseComputeCap(lo)
		if err != nil {
			return bad(err)
		}
		return ComputeRange{Min: c, AtLeast: true}, nil
	}
	lo, hi, ok := strings.Cut(s, "-")
	if !ok {
		hi = lo
	}
	a, err := ParseComputeCap(lo)
	if err != nil {
		return bad(err)
	}
	b, err := ParseComputeCap(hi)
	if err != nil {
		return bad(err)
	}
	if b.Less(a) {
		return bad(errors.New("the range is empty"))
	}
	return ComputeRange{Min: a, Max: b}, nil
}

// Contains reports whether c is in the range.
func (r ComputeRange) Contains(c ComputeCap) bool {
	return !c.Less(r.Min) && (r.AtLeast || !r.Max.Less(c))
}

// String returns the range in the catalog's syntax.
func (r ComputeRange) String() string {
	switch {
	case r.AtLeast:
		return r.Min.String() + "+"
	case r.Min == r.Max:
		return r.Min.String()
	}
	return r.Min.String() + "-" + r.Max.String()
}

// ComputeRange returns the entry's compute range; false when the entry
// sets none (or an invalid one, which Validate reports).
func (m Model) ComputeRange() (ComputeRange, bool) {
	if m.Compute == "" {
		return ComputeRange{}, false
	}
	r, err := ParseComputeRange(m.Compute)
	return r, err == nil
}

// GPU is the GPU a catalog is written for: its profile.
type GPU struct {
	// Name is informational, as nvidia-smi names the GPU.
	Name string `yaml:"name"`
	// Compute is the GPU's compute capability (X.Y).
	Compute string `yaml:"compute"`
	// VRAMMiB is its memory as nvidia-smi reports it (memory.total).
	VRAMMiB int `yaml:"vram_mib"`
}
