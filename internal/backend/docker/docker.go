package docker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"net"
	"net/http"
	"net/url"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/internal/backend"
)

const (
	portLabel = "vramgate.port"
	// runtimeUser is the unprivileged uid:gid every runtime container runs as.
	runtimeUser = "65534:65534"
)

// Backend runs runtimes as Docker containers. With network == "" it publishes
// each runtime's port on 127.0.0.1 (development, orchestrator on the host);
// otherwise containers join that network and are reached by name.
type Backend struct {
	c       *Client
	network string
	noGPU   bool
}

// New returns a Docker backend.
func New(c *Client, network string) *Backend {
	return &Backend{c: c, network: network}
}

// WithoutGPU starts runtimes without the GPU device even when their Spec asks
// for it (CI and tests without a GPU, with fake runtimes), and returns b.
func (b *Backend) WithoutGPU() *Backend {
	b.noGPU = true
	return b
}

var _ backend.Backend = (*Backend)(nil)

type mount struct {
	Type     string `json:"Type"`
	Source   string `json:"Source"`
	Target   string `json:"Target"`
	ReadOnly bool   `json:"ReadOnly"`
}

type deviceRequest struct {
	Driver    string   `json:"Driver"`
	DeviceIDs []string `json:"DeviceIDs"`
}

type portBinding struct {
	HostIP   string `json:"HostIp"`
	HostPort string `json:"HostPort"`
}

type hostConfig struct {
	Mounts         []mount                  `json:"Mounts,omitempty"`
	DeviceRequests []deviceRequest          `json:"DeviceRequests,omitempty"`
	PortBindings   map[string][]portBinding `json:"PortBindings,omitempty"`
	NetworkMode    string                   `json:"NetworkMode,omitempty"`
	ReadonlyRootfs bool                     `json:"ReadonlyRootfs"`
	CapDrop        []string                 `json:"CapDrop"`
	SecurityOpt    []string                 `json:"SecurityOpt"`
	Tmpfs          map[string]string        `json:"Tmpfs"`
	PidsLimit      int64                    `json:"PidsLimit"`
	Init           bool                     `json:"Init"`
	Memory         int64                    `json:"Memory"`
	MemorySwap     int64                    `json:"MemorySwap"`
	ShmSize        int64                    `json:"ShmSize,omitempty"`
	GroupAdd       []string                 `json:"GroupAdd,omitempty"`
}

type createRequest struct {
	Image        string              `json:"Image"`
	Cmd          []string            `json:"Cmd,omitempty"`
	Env          []string            `json:"Env,omitempty"`
	User         string              `json:"User"`
	Labels       map[string]string   `json:"Labels"`
	ExposedPorts map[string]struct{} `json:"ExposedPorts"`
	HostConfig   hostConfig          `json:"HostConfig"`
}

// runtimeMemoryLimit caps container memory unless the Spec asks for more;
// MemorySwap == Memory disables swap beyond the limit.
const runtimeMemoryLimit = 16 << 30

// maxMemoryMiB bounds Spec.MemoryMiB (1 TiB).
const maxMemoryMiB = 1 << 20

// tmpfsDenied are directories a tmpfs must not replace or sit below.
var tmpfsDenied = []string{"/dev", "/proc", "/sys", "/etc"}

// maxShmMiB bounds /dev/shm (64 GiB).
const maxShmMiB = 65536

// within reports whether p is dir or below it.
func within(p, dir string) bool {
	return p == dir || strings.HasPrefix(p, strings.TrimSuffix(dir, "/")+"/")
}

// tmpfsOpts are the mount options of every tmpfs; only the size varies.
const tmpfsOpts = "rw,nosuid,nodev,size="

// tmpfsSize is a tmpfs size the Spec may ask for: a number with an optional
// k, m or g suffix, and nothing else, so no mount option can be smuggled in.
var tmpfsSize = regexp.MustCompile(`^[1-9][0-9]*[kmg]?$`)

// hardenedHostConfig is the security baseline of every runtime container.
// Spec cannot loosen it: the only spec-controlled additions are read-only
// mounts (enforced in Start), extra tmpfs mounts with fixed options, the
// size of /dev/shm, the GPU device and the network settings.
func hardenedHostConfig() hostConfig {
	return hostConfig{
		ReadonlyRootfs: true,
		CapDrop:        []string{"ALL"},
		SecurityOpt:    []string{"no-new-privileges:true"},
		Tmpfs:          map[string]string{"/tmp": tmpfsOpts + "1g"},
		PidsLimit:      4096,
		Init:           true,
		Memory:         runtimeMemoryLimit,
		MemorySwap:     runtimeMemoryLimit,
	}
}

// Pull ensures the image is present locally, pulling it if needed.
func (b *Backend) Pull(ctx context.Context, image string) error {
	return b.ensureImage(ctx, canonicalRef(image))
}

// Start pulls the image if needed, then creates and starts the container.
func (b *Backend) Start(ctx context.Context, spec backend.Spec) (backend.Instance, error) {
	for _, m := range spec.Mounts {
		if !m.ReadOnly {
			return backend.Instance{}, fmt.Errorf("start %s: mount %s must be read-only", spec.Name, m.Target)
		}
		if !filepath.IsAbs(m.Source) {
			return backend.Instance{}, fmt.Errorf("start %s: mount source %q must be an absolute path", spec.Name, m.Source)
		}
	}
	for target, size := range spec.Tmpfs {
		if !filepath.IsAbs(target) || filepath.Clean(target) != target || target == "/" || target == "/tmp" {
			return backend.Instance{}, fmt.Errorf("start %s: tmpfs target %q must be a clean absolute path other than / and /tmp", spec.Name, target)
		}
		for _, d := range tmpfsDenied {
			if within(target, d) {
				return backend.Instance{}, fmt.Errorf("start %s: tmpfs target %q must not be %s or below it", spec.Name, target, d)
			}
		}
		for _, m := range spec.Mounts {
			if t := filepath.Clean(m.Target); within(target, t) || within(t, target) {
				return backend.Instance{}, fmt.Errorf("start %s: tmpfs target %q overlaps mount %s", spec.Name, target, m.Target)
			}
		}
		if !tmpfsSize.MatchString(size) {
			return backend.Instance{}, fmt.Errorf("start %s: tmpfs %s: size %q must be a positive number with an optional k, m or g suffix", spec.Name, target, size)
		}
	}
	if spec.ShmMiB < 0 || spec.ShmMiB > maxShmMiB {
		return backend.Instance{}, fmt.Errorf("start %s: ShmMiB %d must be 0 or between 1 and %d", spec.Name, spec.ShmMiB, maxShmMiB)
	}
	if spec.MemoryMiB < 0 || spec.MemoryMiB > maxMemoryMiB {
		return backend.Instance{}, fmt.Errorf("start %s: MemoryMiB %d must be 0 or between 1 and %d", spec.Name, spec.MemoryMiB, maxMemoryMiB)
	}
	for _, g := range spec.Groups {
		if g <= 0 {
			return backend.Instance{}, fmt.Errorf("start %s: Groups: group id %d must be positive (gid 0 is root's group)", spec.Name, g)
		}
	}
	image := canonicalRef(spec.Image)
	if err := b.ensureImage(ctx, image); err != nil {
		return backend.Instance{}, err
	}
	port := fmt.Sprintf("%d/tcp", spec.Port)
	labels := maps.Clone(spec.Labels)
	if labels == nil {
		labels = map[string]string{}
	}
	labels[portLabel] = strconv.Itoa(spec.Port)
	req := createRequest{
		Image:        image,
		Cmd:          spec.Cmd,
		Env:          spec.Env,
		User:         runtimeUser,
		Labels:       labels,
		ExposedPorts: map[string]struct{}{port: {}},
		HostConfig:   hardenedHostConfig(),
	}
	for target, size := range spec.Tmpfs {
		req.HostConfig.Tmpfs[target] = tmpfsOpts + size
	}
	req.HostConfig.ShmSize = int64(spec.ShmMiB) << 20
	for _, g := range spec.Groups {
		req.HostConfig.GroupAdd = append(req.HostConfig.GroupAdd, strconv.Itoa(g))
	}
	if spec.MemoryMiB > 0 {
		req.HostConfig.Memory = int64(spec.MemoryMiB) << 20
		req.HostConfig.MemorySwap = req.HostConfig.Memory
	}
	for _, m := range spec.Mounts {
		req.HostConfig.Mounts = append(req.HostConfig.Mounts, mount{Type: "bind", Source: m.Source, Target: m.Target, ReadOnly: m.ReadOnly})
	}
	if spec.GPU && !b.noGPU {
		req.HostConfig.DeviceRequests = []deviceRequest{{Driver: "cdi", DeviceIDs: []string{"nvidia.com/gpu=all"}}}
	}
	if b.network == "" {
		req.HostConfig.PortBindings = map[string][]portBinding{port: {{HostIP: "127.0.0.1"}}}
	} else {
		req.HostConfig.NetworkMode = b.network
	}

	var created struct {
		ID string `json:"Id"`
	}
	if err := b.c.do(ctx, http.MethodPost, "/containers/create", url.Values{"name": {spec.Name}}, req, &created); err != nil {
		return backend.Instance{}, fmt.Errorf("create %s: %w", spec.Name, err)
	}
	if err := b.c.do(ctx, http.MethodPost, "/containers/"+created.ID+"/start", nil, nil, nil); err != nil && !isStatus(err, http.StatusNotModified) {
		b.cleanup(ctx, created.ID)
		return backend.Instance{}, fmt.Errorf("start %s: %w", spec.Name, err)
	}
	inst, err := b.Inspect(ctx, created.ID)
	if err != nil {
		b.cleanup(ctx, created.ID)
		return backend.Instance{}, fmt.Errorf("start %s: %w", spec.Name, err)
	}
	if !inst.Running || inst.Endpoint == "" {
		cctx, cancel := cleanupCtx(ctx)
		defer cancel()
		logs, _ := b.Logs(cctx, created.ID, 50)
		_ = b.Remove(cctx, created.ID, 0)
		return backend.Instance{}, fmt.Errorf("start %s: container not running or port not published: %s", spec.Name, strings.TrimSpace(logs))
	}
	return inst, nil
}

// cleanupCtx returns a context that survives cancellation of ctx but cannot
// hang forever.
func cleanupCtx(ctx context.Context) (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
}

// cleanup force-removes a container after a failed start, best effort.
func (b *Backend) cleanup(ctx context.Context, id string) {
	cctx, cancel := cleanupCtx(ctx)
	defer cancel()
	_ = b.Remove(cctx, id, 0)
}

type containerJSON struct {
	ID     string `json:"Id"`
	Name   string `json:"Name"`
	Config struct {
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	State struct {
		Running bool `json:"Running"`
		Pid     int  `json:"Pid"`
	} `json:"State"`
	NetworkSettings struct {
		Ports map[string][]portBinding `json:"Ports"`
	} `json:"NetworkSettings"`
}

// Inspect returns the state of one container.
func (b *Backend) Inspect(ctx context.Context, id string) (backend.Instance, error) {
	var cj containerJSON
	if err := b.c.do(ctx, http.MethodGet, "/containers/"+id+"/json", nil, nil, &cj); err != nil {
		if isStatus(err, http.StatusNotFound) {
			return backend.Instance{}, fmt.Errorf("inspect %s: %w", id, backend.ErrNotFound)
		}
		return backend.Instance{}, fmt.Errorf("inspect %s: %w", id, err)
	}
	inst := backend.Instance{ID: cj.ID, Name: strings.TrimPrefix(cj.Name, "/"), Labels: cj.Config.Labels, Running: cj.State.Running}
	if cj.State.Running {
		inst.PID = cj.State.Pid
	}
	port := cj.Config.Labels[portLabel]
	hostPort := ""
	for _, pb := range cj.NetworkSettings.Ports[port+"/tcp"] {
		if pb.HostPort != "" {
			hostPort = pb.HostPort
			break
		}
	}
	inst.Endpoint = b.endpoint(inst.Name, port, hostPort)
	return inst, nil
}

func (b *Backend) endpoint(name, port, hostPort string) string {
	if b.network != "" {
		return "http://" + net.JoinHostPort(name, port)
	}
	if hostPort == "" {
		return ""
	}
	return "http://" + net.JoinHostPort("127.0.0.1", hostPort)
}

// Remove stops and deletes a container; a missing container is not an error.
func (b *Backend) Remove(ctx context.Context, id string, grace time.Duration) error {
	q := url.Values{"t": {strconv.Itoa(int(grace.Seconds()))}}
	err := b.c.do(ctx, http.MethodPost, "/containers/"+id+"/stop", q, nil, nil)
	if err != nil && !isStatus(err, http.StatusNotModified) && !isStatus(err, http.StatusNotFound) {
		return fmt.Errorf("stop %s: %w", id, err)
	}
	err = b.c.do(ctx, http.MethodDelete, "/containers/"+id, url.Values{"force": {"1"}}, nil, nil)
	if err != nil && !isStatus(err, http.StatusNotFound) {
		return fmt.Errorf("remove %s: %w", id, err)
	}
	return nil
}

type containerSummary struct {
	ID     string            `json:"Id"`
	Names  []string          `json:"Names"`
	Labels map[string]string `json:"Labels"`
	State  string            `json:"State"`
	Ports  []struct {
		IP          string `json:"IP"`
		PrivatePort int    `json:"PrivatePort"`
		PublicPort  int    `json:"PublicPort"`
	} `json:"Ports"`
}

// List returns all containers, running or not, carrying every given label.
func (b *Backend) List(ctx context.Context, labels map[string]string) ([]backend.Instance, error) {
	sel := make([]string, 0, len(labels))
	for k, v := range labels {
		sel = append(sel, k+"="+v)
	}
	sort.Strings(sel)
	filters, err := json.Marshal(map[string][]string{"label": sel})
	if err != nil {
		return nil, err
	}
	var cs []containerSummary
	if err := b.c.do(ctx, http.MethodGet, "/containers/json", url.Values{"all": {"1"}, "filters": {string(filters)}}, nil, &cs); err != nil {
		return nil, fmt.Errorf("list containers: %w", err)
	}
	out := make([]backend.Instance, 0, len(cs))
	for _, c := range cs {
		inst := backend.Instance{ID: c.ID, Labels: c.Labels, Running: c.State == "running"}
		if len(c.Names) > 0 {
			inst.Name = strings.TrimPrefix(c.Names[0], "/")
		}
		port := c.Labels[portLabel]
		hostPort := ""
		for _, p := range c.Ports {
			if strconv.Itoa(p.PrivatePort) == port && p.PublicPort != 0 {
				hostPort = strconv.Itoa(p.PublicPort)
				break
			}
		}
		inst.Endpoint = b.endpoint(inst.Name, port, hostPort)
		out = append(out, inst)
	}
	return out, nil
}

// Logs returns the last tail lines of stdout and stderr.
func (b *Backend) Logs(ctx context.Context, id string, tail int) (string, error) {
	q := url.Values{"stdout": {"1"}, "stderr": {"1"}, "tail": {strconv.Itoa(tail)}}
	rc, err := b.c.stream(ctx, http.MethodGet, "/containers/"+id+"/logs", q, nil)
	if err != nil {
		return "", fmt.Errorf("logs %s: %w", id, err)
	}
	defer rc.Close()
	var out strings.Builder
	err = demux(&out, rc)
	return out.String(), err
}

// demux decodes Docker's multiplexed log stream (8-byte frame headers, used
// for containers without a TTY), merging stdout and stderr.
func demux(w io.Writer, r io.Reader) error {
	var hdr [8]byte
	for {
		if _, err := io.ReadFull(r, hdr[:]); err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if _, err := io.CopyN(w, r, int64(binary.BigEndian.Uint32(hdr[4:]))); err != nil {
			return err
		}
	}
}

func (b *Backend) ensureImage(ctx context.Context, ref string) error {
	err := b.c.do(ctx, http.MethodGet, "/images/"+ref+"/json", nil, nil, nil)
	if err == nil {
		return nil
	}
	if !isStatus(err, http.StatusNotFound) {
		return fmt.Errorf("inspect image %s: %w", ref, err)
	}
	repo, tag := splitRef(ref)
	rc, err := b.c.stream(ctx, http.MethodPost, "/images/create", url.Values{"fromImage": {repo}, "tag": {tag}}, nil)
	if err != nil {
		return fmt.Errorf("pull %s: %w", ref, err)
	}
	defer rc.Close()
	dec := json.NewDecoder(rc)
	for {
		var msg struct {
			Error string `json:"error"`
		}
		if err := dec.Decode(&msg); errors.Is(err, io.EOF) {
			return nil
		} else if err != nil {
			return fmt.Errorf("pull %s: %w", ref, err)
		}
		if msg.Error != "" {
			return fmt.Errorf("pull %s: %s", ref, msg.Error)
		}
	}
}

// splitRef splits an image reference into the repository and the tag or
// digest to pull. A digest wins over a tag.
func splitRef(ref string) (repo, tag string) {
	if name, digest, ok := strings.Cut(ref, "@"); ok {
		ref, tag = name, digest
	}
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		if tag == "" {
			tag = ref[i+1:]
		}
		ref = ref[:i]
	}
	if tag == "" {
		tag = "latest"
	}
	return ref, tag
}

// canonicalRef drops the tag from "repo:tag@digest" so the digest alone
// identifies the image.
func canonicalRef(ref string) string {
	repo, tag := splitRef(ref)
	if strings.HasPrefix(tag, "sha256:") {
		return repo + "@" + tag
	}
	return repo + ":" + tag
}
