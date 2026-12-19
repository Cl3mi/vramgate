package docker

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/Cl3mi/vramgate/internal/backend"
)

var digest = "sha256:" + strings.Repeat("d", 64)

// fakeEngine is a minimal Docker Engine API.
type fakeEngine struct {
	t       *testing.T
	mu      sync.Mutex
	images  map[string]bool
	pulled  []string
	created []createRequest
	filters string
	noPort  bool
	deleted []string
}

func newEngine(t *testing.T) (*fakeEngine, *Client) {
	e := &fakeEngine{t: t, images: map[string]bool{}}
	srv := httptest.NewServer(e)
	t.Cleanup(srv.Close)
	c, err := NewClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	return e, c
}

func notFound(w http.ResponseWriter) {
	w.WriteHeader(http.StatusNotFound)
	_, _ = w.Write([]byte(`{"message":"not found"}`))
}

func (e *fakeEngine) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	recordCall(r)
	e.mu.Lock()
	defer e.mu.Unlock()
	p := strings.TrimPrefix(r.URL.Path, "/"+apiVersion)
	switch {
	case r.Method == http.MethodGet && strings.HasPrefix(p, "/images/") && strings.HasSuffix(p, "/json"):
		if !e.images[strings.TrimSuffix(strings.TrimPrefix(p, "/images/"), "/json")] {
			notFound(w)
		}
	case r.Method == http.MethodPost && p == "/images/create":
		ref := r.URL.Query().Get("fromImage") + "@" + r.URL.Query().Get("tag")
		e.pulled = append(e.pulled, ref)
		e.images[ref] = true
		_, _ = w.Write([]byte("{\"status\":\"Pulling\"}\n{\"status\":\"Done\"}\n"))
	case r.Method == http.MethodPost && p == "/containers/create":
		var req createRequest
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
			e.t.Errorf("decode create: %v", err)
		}
		e.created = append(e.created, req)
		_, _ = w.Write([]byte(`{"Id":"c1"}`))
	case r.Method == http.MethodPost && p == "/containers/c1/start":
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodGet && p == "/containers/c1/json":
		labels, _ := json.Marshal(e.created[len(e.created)-1].Labels)
		if e.noPort {
			_, _ = w.Write([]byte(`{"Id":"c1","Name":"/vramgate-m1","Config":{"Labels":` + string(labels) + `},
				"State":{"Running":false},"NetworkSettings":{"Ports":{}}}`))
			break
		}
		_, _ = w.Write([]byte(`{"Id":"c1","Name":"/vramgate-m1","Config":{"Labels":` + string(labels) + `},
			"State":{"Running":true,"Pid":4242},
			"NetworkSettings":{"Ports":{"8080/tcp":[{"HostIp":"127.0.0.1","HostPort":"49153"}]}}}`))
	case r.Method == http.MethodGet && p == "/containers/c2/json":
		_, _ = w.Write([]byte(`{"Id":"c2","Name":"/vramgate-m2","Config":{"Labels":{"vramgate.port":"8080"}},
			"State":{"Running":false,"Pid":77},"NetworkSettings":{"Ports":{}}}`))
	case r.Method == http.MethodPost && p == "/containers/c1/stop":
		w.WriteHeader(http.StatusNoContent)
	case r.Method == http.MethodDelete && p == "/containers/c1":
		e.deleted = append(e.deleted, p)
		w.WriteHeader(http.StatusNoContent)
	case p == "/containers/gone/stop" || p == "/containers/gone" || p == "/containers/gone/json":
		notFound(w)
	case r.Method == http.MethodGet && p == "/containers/json":
		e.filters = r.URL.Query().Get("filters")
		_, _ = w.Write([]byte(`[{"Id":"c1","Names":["/vramgate-m1"],"State":"running",
			"Labels":{"vramgate.managed":"true","vramgate.port":"8080"},
			"Ports":[{"IP":"127.0.0.1","PrivatePort":8080,"PublicPort":49153,"Type":"tcp"}]}]`))
	case r.Method == http.MethodGet && p == "/containers/c1/logs":
		for _, frame := range []struct {
			stream byte
			data   string
		}{{1, "hello\n"}, {2, "oops\n"}} {
			hdr := make([]byte, 8)
			hdr[0] = frame.stream
			binary.BigEndian.PutUint32(hdr[4:], uint32(len(frame.data)))
			_, _ = w.Write(append(hdr, frame.data...))
		}
	default:
		e.t.Errorf("unexpected request %s %s", r.Method, r.URL)
		notFound(w)
	}
}

func testSpec() backend.Spec {
	return backend.Spec{
		Name:   "vramgate-m1",
		Image:  "ghcr.io/org/img:tag@" + digest,
		Cmd:    []string{"--model", "/models/w.gguf"},
		Env:    []string{"HOME=/tmp"},
		Labels: map[string]string{"vramgate.managed": "true"},
		Mounts: []backend.Mount{{Source: "/store/m1", Target: "/models", ReadOnly: true}},
		GPU:    true,
		Port:   8080,
	}
}

func TestStartPullsImageAndAppliesHardening(t *testing.T) {
	e, c := newEngine(t)
	inst, err := New(c, "").Start(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if want := []string{"ghcr.io/org/img@" + digest}; !reflect.DeepEqual(e.pulled, want) {
		t.Fatalf("pulled = %v, want %v", e.pulled, want)
	}
	req := e.created[0]
	hc := req.HostConfig
	switch {
	case req.Image != "ghcr.io/org/img@"+digest:
		t.Errorf("Image = %q, want canonical digest ref", req.Image)
	case req.User != "65534:65534":
		t.Errorf("User = %q", req.User)
	case !hc.ReadonlyRootfs:
		t.Error("root filesystem is writable")
	case !reflect.DeepEqual(hc.CapDrop, []string{"ALL"}):
		t.Errorf("CapDrop = %v", hc.CapDrop)
	case !reflect.DeepEqual(hc.SecurityOpt, []string{"no-new-privileges:true"}):
		t.Errorf("SecurityOpt = %v", hc.SecurityOpt)
	case hc.Tmpfs["/tmp"] == "":
		t.Error("no tmpfs on /tmp")
	case hc.PidsLimit <= 0:
		t.Error("no pids limit")
	case hc.Memory != runtimeMemoryLimit || hc.MemorySwap != runtimeMemoryLimit:
		t.Errorf("Memory = %d, MemorySwap = %d", hc.Memory, hc.MemorySwap)
	case !reflect.DeepEqual(hc.DeviceRequests, []deviceRequest{{Driver: "cdi", DeviceIDs: []string{"nvidia.com/gpu=all"}}}):
		t.Errorf("DeviceRequests = %+v", hc.DeviceRequests)
	case !reflect.DeepEqual(hc.PortBindings["8080/tcp"], []portBinding{{HostIP: "127.0.0.1"}}):
		t.Errorf("PortBindings = %+v, want loopback only", hc.PortBindings)
	case !reflect.DeepEqual(hc.Mounts, []mount{{Type: "bind", Source: "/store/m1", Target: "/models", ReadOnly: true}}):
		t.Errorf("Mounts = %+v", hc.Mounts)
	case req.Labels["vramgate.port"] != "8080" || req.Labels["vramgate.managed"] != "true":
		t.Errorf("Labels = %v", req.Labels)
	}
	if inst.Endpoint != "http://127.0.0.1:49153" || inst.Name != "vramgate-m1" || !inst.Running {
		t.Fatalf("instance = %+v", inst)
	}
}

func TestPullIssuesPullRequest(t *testing.T) {
	e, c := newEngine(t)
	b := New(c, "")
	for range 2 {
		if err := b.Pull(context.Background(), "ghcr.io/org/img:tag@"+digest); err != nil {
			t.Fatalf("Pull: %v", err)
		}
	}
	if want := []string{"ghcr.io/org/img@" + digest}; !reflect.DeepEqual(e.pulled, want) {
		t.Fatalf("pulled = %v, want %v (second Pull must be a no-op)", e.pulled, want)
	}
}

func TestStartOnNetworkUsesContainerName(t *testing.T) {
	e, c := newEngine(t)
	e.images["ghcr.io/org/img@"+digest] = true
	inst, err := New(c, "vramgate_runtime").Start(context.Background(), testSpec())
	if err != nil {
		t.Fatalf("Start: %v", err)
	}
	if len(e.pulled) != 0 {
		t.Errorf("pulled %v although the image was present", e.pulled)
	}
	hc := e.created[0].HostConfig
	if hc.NetworkMode != "vramgate_runtime" || hc.PortBindings != nil {
		t.Errorf("NetworkMode = %q, PortBindings = %v", hc.NetworkMode, hc.PortBindings)
	}
	if inst.Endpoint != "http://vramgate-m1:8080" {
		t.Errorf("Endpoint = %q", inst.Endpoint)
	}
}

func TestStartWithoutGPUOmitsDevice(t *testing.T) {
	e, c := newEngine(t)
	if _, err := New(c, "").WithoutGPU().Start(context.Background(), testSpec()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if hc := e.created[0].HostConfig; hc.DeviceRequests != nil || !hc.ReadonlyRootfs {
		t.Errorf("DeviceRequests = %+v, ReadonlyRootfs = %v; want no device and the usual hardening", hc.DeviceRequests, hc.ReadonlyRootfs)
	}
}

func TestRemoveIgnoresMissingContainer(t *testing.T) {
	_, c := newEngine(t)
	if err := New(c, "").Remove(context.Background(), "gone", 0); err != nil {
		t.Fatalf("Remove: %v", err)
	}
}

func TestListFiltersByLabel(t *testing.T) {
	e, c := newEngine(t)
	insts, err := New(c, "").List(context.Background(), map[string]string{"vramgate.managed": "true"})
	if err != nil {
		t.Fatalf("List: %v", err)
	}
	var f map[string][]string
	if err := json.Unmarshal([]byte(e.filters), &f); err != nil || !reflect.DeepEqual(f["label"], []string{"vramgate.managed=true"}) {
		t.Fatalf("filters = %q (%v)", e.filters, err)
	}
	if len(insts) != 1 || insts[0].Endpoint != "http://127.0.0.1:49153" || insts[0].Name != "vramgate-m1" || !insts[0].Running {
		t.Fatalf("List = %+v", insts)
	}
}

func TestLogsDemultiplexes(t *testing.T) {
	_, c := newEngine(t)
	logs, err := New(c, "").Logs(context.Background(), "c1", 10)
	if err != nil || logs != "hello\noops\n" {
		t.Fatalf("Logs = %q, %v", logs, err)
	}
}

func TestSplitRef(t *testing.T) {
	for ref, want := range map[string][2]string{
		"ghcr.io/org/img:tag@" + digest: {"ghcr.io/org/img", digest},
		"ghcr.io/org/img@" + digest:     {"ghcr.io/org/img", digest},
		"localhost:5000/img:1.2":        {"localhost:5000/img", "1.2"},
		"img":                           {"img", "latest"},
	} {
		repo, tag := splitRef(ref)
		if repo != want[0] || tag != want[1] {
			t.Errorf("splitRef(%q) = %q, %q; want %q, %q", ref, repo, tag, want[0], want[1])
		}
	}
}

func TestNewClientRejectsUnknownScheme(t *testing.T) {
	if _, err := NewClient("ssh://host"); err == nil {
		t.Fatal("NewClient accepted ssh://")
	}
	if _, err := NewClient("unix:///var/run/docker.sock"); err != nil {
		t.Fatalf("NewClient(unix): %v", err)
	}
}

func TestStartRejectsWritableMount(t *testing.T) {
	e, c := newEngine(t)
	spec := testSpec()
	spec.Mounts[0].ReadOnly = false
	if _, err := New(c, "").Start(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "read-only") {
		t.Fatalf("Start err = %v, want read-only rejection", err)
	}
	if len(e.created) != 0 || len(e.pulled) != 0 {
		t.Fatalf("engine was contacted: created=%d pulled=%v", len(e.created), e.pulled)
	}
}

func TestStartAddsTmpfsAndShm(t *testing.T) {
	e, c := newEngine(t)
	spec := testSpec()
	spec.Tmpfs = map[string]string{"/cache": "2g"}
	spec.ShmMiB = 2048
	if _, err := New(c, "").Start(context.Background(), spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	hc := e.created[0].HostConfig
	want := map[string]string{"/tmp": "rw,nosuid,nodev,size=1g", "/cache": "rw,nosuid,nodev,size=2g"}
	if !reflect.DeepEqual(hc.Tmpfs, want) {
		t.Errorf("Tmpfs = %v, want %v", hc.Tmpfs, want)
	}
	if hc.ShmSize != 2048<<20 {
		t.Errorf("ShmSize = %d, want 2 GiB", hc.ShmSize)
	}
}

func TestStartMemoryLimit(t *testing.T) {
	for name, tc := range map[string]struct {
		memoryMiB int
		want      int64
	}{
		"default":  {0, runtimeMemoryLimit},
		"explicit": {40960, 40960 << 20},
	} {
		e, c := newEngine(t)
		spec := testSpec()
		spec.MemoryMiB = tc.memoryMiB
		if _, err := New(c, "").Start(context.Background(), spec); err != nil {
			t.Fatalf("%s: Start: %v", name, err)
		}
		hc := e.created[0].HostConfig
		if hc.Memory != tc.want || hc.MemorySwap != tc.want {
			t.Errorf("%s: Memory = %d, MemorySwap = %d, want both %d (swap off)", name, hc.Memory, hc.MemorySwap, tc.want)
		}
	}
}

func TestStartRejectsBadMemoryMiB(t *testing.T) {
	for _, n := range []int{-1, 1<<20 + 1} {
		e, c := newEngine(t)
		spec := testSpec()
		spec.MemoryMiB = n
		if _, err := New(c, "").Start(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "MemoryMiB") {
			t.Fatalf("MemoryMiB %d: Start err = %v, want MemoryMiB rejection", n, err)
		}
		if len(e.created) != 0 {
			t.Fatal("engine was contacted")
		}
	}
}

func TestStartDefaultsShmAndTmpfs(t *testing.T) {
	e, c := newEngine(t)
	if _, err := New(c, "").Start(context.Background(), testSpec()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	hc := e.created[0].HostConfig
	if len(hc.Tmpfs) != 1 || hc.ShmSize != 0 {
		t.Errorf("Tmpfs = %v, ShmSize = %d; want only /tmp and Docker's default shm", hc.Tmpfs, hc.ShmSize)
	}
}

func TestStartRejectsBadTmpfs(t *testing.T) {
	for name, tmpfs := range map[string]map[string]string{
		"replaces /tmp":  {"/tmp": "8g"},
		"root":           {"/": "1g"},
		"relative":       {"cache": "1g"},
		"unclean":        {"/a/../cache": "1g"},
		"options":        {"/cache": "1g,exec,suid"},
		"no size":        {"/cache": ""},
		"negative size":  {"/cache": "-1g"},
		"unknown suffix": {"/cache": "1t"},
		"zero size":      {"/cache": "0"},
		"zero g":         {"/cache": "0g"},
		"dev":            {"/dev": "1g"},
		"dev below":      {"/dev/shm": "1g"},
		"proc":           {"/proc": "1g"},
		"sys below":      {"/sys/fs": "1g"},
		"etc":            {"/etc": "1g"},
		"etc below":      {"/etc/ssl": "1g"},
		"mount target":   {"/models": "1g"},
		"below mount":    {"/models/cache": "1g"},
		"above mount":    {"/": "1g"},
	} {
		t.Run(name, func(t *testing.T) {
			e, c := newEngine(t)
			spec := testSpec()
			spec.Tmpfs = tmpfs
			if _, err := New(c, "").Start(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "tmpfs") {
				t.Fatalf("Start err = %v, want tmpfs rejection", err)
			}
			if len(e.created) != 0 {
				t.Fatal("engine was contacted")
			}
		})
	}
}

func TestStartAddsGroups(t *testing.T) {
	e, c := newEngine(t)
	spec := testSpec()
	spec.Groups = []int{1000}
	if _, err := New(c, "").Start(context.Background(), spec); err != nil {
		t.Fatalf("Start: %v", err)
	}
	created := e.created[0]
	if created.User != runtimeUser {
		t.Errorf("User = %q, want %q: groups must not change the uid", created.User, runtimeUser)
	}
	if want := []string{"1000"}; !reflect.DeepEqual(created.HostConfig.GroupAdd, want) {
		t.Errorf("GroupAdd = %v, want %v", created.HostConfig.GroupAdd, want)
	}
}

func TestStartRejectsBadGroups(t *testing.T) {
	for _, g := range []int{0, -1} {
		e, c := newEngine(t)
		spec := testSpec()
		spec.Groups = []int{g}
		if _, err := New(c, "").Start(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "Groups") {
			t.Fatalf("group %d: Start err = %v, want Groups rejection", g, err)
		}
		if len(e.created) != 0 {
			t.Fatal("engine was contacted")
		}
	}
}

func TestStartRejectsBadShmMiB(t *testing.T) {
	for _, n := range []int{-1, 65537} {
		e, c := newEngine(t)
		spec := testSpec()
		spec.ShmMiB = n
		if _, err := New(c, "").Start(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "ShmMiB") {
			t.Fatalf("ShmMiB %d: Start err = %v, want ShmMiB rejection", n, err)
		}
		if len(e.created) != 0 {
			t.Fatal("engine was contacted")
		}
	}
}

func TestStartRejectsRelativeMountSource(t *testing.T) {
	e, c := newEngine(t)
	spec := testSpec()
	spec.Mounts[0].Source = ".data/models/m1"
	if _, err := New(c, "").Start(context.Background(), spec); err == nil || !strings.Contains(err.Error(), "absolute") {
		t.Fatalf("Start err = %v, want absolute-path rejection", err)
	}
	if len(e.created) != 0 || len(e.pulled) != 0 {
		t.Fatalf("engine was contacted: created=%d pulled=%v", len(e.created), e.pulled)
	}
}

func TestStartFailsFastWhenNotRunning(t *testing.T) {
	e, c := newEngine(t)
	e.noPort = true
	_, err := New(c, "").Start(context.Background(), testSpec())
	if err == nil || !strings.Contains(err.Error(), "container not running or port not published") {
		t.Fatalf("Start err = %v", err)
	}
	if !strings.Contains(err.Error(), "hello") {
		t.Errorf("error lacks container logs: %v", err)
	}
	if !reflect.DeepEqual(e.deleted, []string{"/containers/c1"}) {
		t.Errorf("deleted = %v, want container removed", e.deleted)
	}
}

func TestInspectReportsPIDAndNotFound(t *testing.T) {
	_, c := newEngine(t)
	b := New(c, "")
	if _, err := b.Start(context.Background(), testSpec()); err != nil {
		t.Fatalf("Start: %v", err)
	}
	inst, err := b.Inspect(context.Background(), "c1")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if inst.PID != 4242 || !inst.Running || inst.Endpoint != "http://127.0.0.1:49153" {
		t.Fatalf("Inspect = %+v", inst)
	}
	if _, err := b.Inspect(context.Background(), "gone"); !errors.Is(err, backend.ErrNotFound) {
		t.Fatalf("Inspect(gone) err = %v, want ErrNotFound", err)
	}
}

func TestInspectStoppedContainerReportsNoPID(t *testing.T) {
	_, c := newEngine(t)
	b := New(c, "")
	inst, err := b.Inspect(context.Background(), "c2")
	if err != nil {
		t.Fatalf("Inspect: %v", err)
	}
	if inst.Running || inst.PID != 0 || inst.Endpoint != "" {
		t.Fatalf("Inspect = %+v, want not running, PID 0, no endpoint", inst)
	}
}
