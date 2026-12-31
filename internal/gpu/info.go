package gpu

import (
	"context"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

// Info describes a GPU: what vramgate checks a catalog against.
type Info struct {
	Name string
	// ComputeCap is the CUDA compute capability ("7.5"), "" when the
	// driver does not report it.
	ComputeCap string
	MemoryMiB  int
	Driver     string
}

// Describer is a GPU that can describe itself.
type Describer interface {
	Info(ctx context.Context) (Info, error)
}

var (
	_ Describer = NvidiaSMI{}
	_ Describer = (*Fake)(nil)
)

// Info implements Describer.
func (n NvidiaSMI) Info(ctx context.Context) (Info, error) {
	out, err := n.query(ctx, "--query-gpu=name,compute_cap,memory.total,driver_version")
	if err != nil {
		return Info{}, err
	}
	return parseInfo(out)
}

// parseInfo parses the first "name, compute_cap, memory.total,
// driver_version" line. A compute capability that is not X.Y ("[N/A]")
// is left empty.
func parseInfo(out string) (Info, error) {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	f := strings.Split(line, ",")
	if len(f) != 4 {
		return Info{}, fmt.Errorf("nvidia-smi: unexpected GPU line %q", line)
	}
	for i := range f {
		f[i] = strings.TrimSpace(f[i])
	}
	mem, err := strconv.Atoi(f[2])
	if err != nil || mem <= 0 {
		return Info{}, fmt.Errorf("nvidia-smi: unexpected memory.total %q", f[2])
	}
	i := Info{Name: f[0], MemoryMiB: mem, Driver: f[3]}
	if major, minor, ok := strings.Cut(f[1], "."); ok && digits(major) && digits(minor) {
		i.ComputeCap = f[1]
	}
	return i, nil
}

func digits(s string) bool {
	return s != "" && strings.Trim(s, "0123456789") == ""
}

// SetInfo sets what Info returns.
func (f *Fake) SetInfo(i Info) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.info = &i
}

// Info implements Describer: an error until SetInfo.
func (f *Fake) Info(context.Context) (Info, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.info == nil {
		return Info{}, errors.New("fake GPU: no info set")
	}
	return *f.info, nil
}
