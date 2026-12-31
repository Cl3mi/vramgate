// Package gpu reads GPU memory figures. The nvidia-smi implementation shells
// out instead of binding NVML through cgo, which keeps the binary static.
package gpu

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"
)

// GPU reports memory of one GPU.
type GPU interface {
	// TotalMiB is the GPU's total memory.
	TotalMiB(ctx context.Context) (int, error)
	// ProcessMiB is the GPU memory used by the process pid and its
	// descendants (a container's main process is often an init that starts
	// the runtime); 0 if they use none.
	ProcessMiB(ctx context.Context, pid int) (int, error)
}

// NvidiaSMI queries GPU Index through the nvidia-smi tool. Process trees
// are read from the host's /proc, so the caller must share the host's pid
// namespace (true for vramgate on the host).
type NvidiaSMI struct {
	Path     string // default "nvidia-smi"
	Index    int
	ProcRoot string // default "/proc"
}

var _ GPU = NvidiaSMI{}

// smiTimeout bounds one nvidia-smi call; the tool can hang on a wedged GPU.
const smiTimeout = 10 * time.Second

func (n NvidiaSMI) query(ctx context.Context, args ...string) (string, error) {
	ctx, cancel := context.WithTimeout(ctx, smiTimeout)
	defer cancel()
	path := n.Path
	if path == "" {
		path = "nvidia-smi"
	}
	args = append([]string{"-i", strconv.Itoa(n.Index), "--format=csv,noheader,nounits"}, args...)
	cmd := exec.CommandContext(ctx, path, args...) //nolint:gosec // G204: fixed tool, arguments built here
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return "", fmt.Errorf("nvidia-smi: %w: %s", err, strings.TrimSpace(string(ee.Stderr)))
		}
		return "", fmt.Errorf("nvidia-smi: %w", err)
	}
	return string(out), nil
}

// TotalMiB implements GPU.
func (n NvidiaSMI) TotalMiB(ctx context.Context) (int, error) {
	out, err := n.query(ctx, "--query-gpu=memory.total")
	if err != nil {
		return 0, err
	}
	return parseTotal(out)
}

// ProcessMiB implements GPU.
func (n NvidiaSMI) ProcessMiB(ctx context.Context, pid int) (int, error) {
	if pid <= 1 {
		return 0, fmt.Errorf("gpu: refusing to measure pid %d", pid)
	}
	out, err := n.query(ctx, "--query-compute-apps=pid,used_memory")
	if err != nil {
		return 0, err
	}
	procs, err := parseApps(out)
	if err != nil {
		return 0, err
	}
	root := n.ProcRoot
	if root == "" {
		root = "/proc"
	}
	tree, err := processTree(root, pid)
	if err != nil {
		return 0, err
	}
	total := 0
	for _, p := range tree {
		total += procs[p]
	}
	return total, nil
}

// maxTree bounds the process tree walk (runtime containers have a pids limit
// of 4096).
const maxTree = 4096

// processTree returns pid and its descendants, from the children lists the
// kernel keeps per thread in /proc/<pid>/task/<tid>/children. A process that
// is gone yields just pid; a live one without children files means the
// kernel lacks CONFIG_PROC_CHILDREN, which is an error (it would silently
// measure 0).
func processTree(root string, pid int) ([]int, error) {
	tree := []int{pid}
	seen := map[int]bool{pid: true}
	for i := 0; i < len(tree); i++ {
		files, _ := filepath.Glob(filepath.Join(root, strconv.Itoa(tree[i]), "task", "*", "children"))
		if i == 0 && len(files) == 0 {
			if _, err := os.Stat(filepath.Join(root, strconv.Itoa(pid))); err == nil {
				return nil, fmt.Errorf("gpu: %s/%d/task/*/children missing (kernel without CONFIG_PROC_CHILDREN?)", root, pid)
			}
		}
		for _, f := range files {
			data, err := os.ReadFile(f) //nolint:gosec // G304: path built from a pid under /proc
			if err != nil {
				continue // the process exited meanwhile
			}
			for _, field := range strings.Fields(string(data)) {
				c, err := strconv.Atoi(field)
				if err != nil || seen[c] {
					continue
				}
				if len(tree) >= maxTree {
					return tree, nil
				}
				seen[c] = true
				tree = append(tree, c)
			}
		}
	}
	return tree, nil
}

func parseTotal(out string) (int, error) {
	line, _, _ := strings.Cut(strings.TrimSpace(out), "\n")
	v, err := strconv.Atoi(strings.TrimSpace(line))
	if err != nil || v <= 0 {
		return 0, fmt.Errorf("nvidia-smi: unexpected memory.total %q", line)
	}
	return v, nil
}

// parseApps parses "pid, used_memory" lines into MiB per pid. Rows whose
// memory is not a number are skipped so one row cannot break all measurements.
func parseApps(out string) (map[int]int, error) {
	procs := map[int]int{}
	for line := range strings.Lines(out) {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		pidS, memS, ok := strings.Cut(line, ",")
		pid, err := strconv.Atoi(strings.TrimSpace(pidS))
		if !ok || err != nil {
			return nil, fmt.Errorf("nvidia-smi: unexpected compute-apps line %q", line)
		}
		mem, err := strconv.Atoi(strings.TrimSpace(memS))
		if err != nil {
			continue // "[N/A]" or "[Insufficient Permissions]": not measurable
		}
		procs[pid] += mem
	}
	return procs, nil
}

// Fake is a GPU for tests.
type Fake struct {
	mu    sync.Mutex
	total int
	procs map[int]int
	info  *Info
}

var _ GPU = (*Fake)(nil)

// NewFake returns a fake GPU with totalMiB of memory.
func NewFake(totalMiB int) *Fake {
	return &Fake{total: totalMiB, procs: map[int]int{}}
}

// SetProcess records that pid uses mib (0 removes it).
func (f *Fake) SetProcess(pid, mib int) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if mib == 0 {
		delete(f.procs, pid)
		return
	}
	f.procs[pid] = mib
}

// TotalMiB implements GPU.
func (f *Fake) TotalMiB(context.Context) (int, error) { return f.total, nil }

// ProcessMiB implements GPU.
func (f *Fake) ProcessMiB(_ context.Context, pid int) (int, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.procs[pid], nil
}
