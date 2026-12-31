package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"
)

const installDriver = "install the NVIDIA driver; nvidia-smi must be on PATH and list the GPU"

// checkDriver: nvidia-smi runs and lists a GPU, with the driver version,
// memory and compute capability.
func checkDriver(ctx context.Context, env *Env) Result {
	out, err := env.Command(ctx, "nvidia-smi", "--query-gpu=driver_version,name,memory.total,compute_cap", "--format=csv,noheader,nounits")
	if errors.Is(err, exec.ErrNotFound) {
		return Result{Status: Fail, Message: "nvidia-smi not found", Fix: installDriver}
	}
	if err != nil {
		return Result{Status: Fail, Message: fmt.Sprintf("nvidia-smi: %v", err), Fix: installDriver}
	}
	var gpus []string
	driver := ""
	for line := range strings.Lines(strings.TrimSpace(out)) {
		f := strings.Split(line, ",")
		if len(f) != 4 {
			continue
		}
		driver = strings.TrimSpace(f[0])
		desc := strings.TrimSpace(f[2]) + " MiB"
		if cc := strings.TrimSpace(f[3]); cc != "" && !strings.HasPrefix(cc, "[") {
			desc += ", compute " + cc
		}
		gpus = append(gpus, fmt.Sprintf("%s (%s)", strings.TrimSpace(f[1]), desc))
	}
	if len(gpus) == 0 {
		return Result{Status: Fail, Message: fmt.Sprintf("nvidia-smi lists no GPU: %q", strings.TrimSpace(out)), Fix: installDriver}
	}
	return Result{Status: OK, Message: fmt.Sprintf("driver %s: %s", driver, strings.Join(gpus, ", "))}
}

// cudaVersion is the CUDA version in nvidia-smi's header: "CUDA Version:
// 12.4", or "CUDA UMD Version: 13.5" from driver 580 on.
var cudaVersion = regexp.MustCompile(`(?i)CUDA (?:UMD )?Version:\s*([0-9]+)\.([0-9]+)`)

// minCUDAMajor is the CUDA major version the runtime images are built
// for (llama.cpp, TEI, speaches and vLLM images for CUDA 12).
const minCUDAMajor = 12

// checkCUDA: the driver supports CUDA 12 or later.
func checkCUDA(ctx context.Context, env *Env) Result {
	out, err := env.Command(ctx, "nvidia-smi")
	if err != nil {
		return Result{Status: Fail, Message: fmt.Sprintf("nvidia-smi: %v", err), Fix: installDriver}
	}
	m := cudaVersion.FindStringSubmatch(out)
	if m == nil {
		return Result{Status: Warn, Message: "nvidia-smi reports no CUDA version", Fix: "update the NVIDIA driver to one for CUDA 12 or later"}
	}
	major, _ := strconv.Atoi(m[1])
	if major < minCUDAMajor {
		return Result{Status: Fail, Message: fmt.Sprintf("the driver supports CUDA %s.%s; the runtime images need %d or later", m[1], m[2], minCUDAMajor),
			Fix: fmt.Sprintf("update the NVIDIA driver to one for CUDA %d or later", minCUDAMajor)}
	}
	return Result{Status: OK, Message: fmt.Sprintf("CUDA %s.%s (the driver's)", m[1], m[2])}
}

const generateCDI = "install the NVIDIA Container Toolkit and generate the spec: sudo nvidia-ctk cdi generate --output=/etc/cdi/nvidia.yaml"

// cdiSpec is the part of a CDI spec the check reads.
type cdiSpec struct {
	Kind    string `yaml:"kind"`
	Devices []struct {
		Name string `yaml:"name"`
	} `yaml:"devices"`
}

// checkCDI: a CDI spec for nvidia.com/gpu has the device "all", which
// runtimes request (nvidia.com/gpu=all).
func checkCDI(_ context.Context, env *Env) Result {
	var problems []string
	for _, dir := range env.CDIDirs {
		files, _ := filepath.Glob(filepath.Join(dir, "*"))
		for _, file := range files {
			if ext := filepath.Ext(file); ext != ".yaml" && ext != ".yml" && ext != ".json" {
				continue
			}
			data, err := os.ReadFile(file)
			if err != nil {
				problems = append(problems, err.Error())
				continue
			}
			var spec cdiSpec
			if err := yaml.Unmarshal(data, &spec); err != nil || spec.Kind != "nvidia.com/gpu" {
				continue // another vendor's spec, or not one
			}
			names := make([]string, 0, len(spec.Devices))
			for _, d := range spec.Devices {
				names = append(names, d.Name)
			}
			if slices.Contains(names, "all") {
				return Result{Status: OK, Message: fmt.Sprintf("%s: nvidia.com/gpu devices %s", file, strings.Join(names, ", "))}
			}
			problems = append(problems, fmt.Sprintf("%s has no device all (only %s)", file, strings.Join(names, ", ")))
		}
	}
	msg := fmt.Sprintf("no CDI spec for nvidia.com/gpu in %s", strings.Join(env.CDIDirs, " or "))
	if len(problems) > 0 {
		msg += ": " + strings.Join(problems, "; ")
	}
	return Result{Status: Fail, Message: msg, Fix: generateCDI}
}
