package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const (
	fixture = "testdata/good.json"
	// localBuild is the orchestrator image of the fixture: a local build,
	// pinned by its ID.
	localBuild = "vramgate:test-1=sha256:1111111111111111111111111111111111111111111111111111111111111111"
)

func load(t *testing.T) []container {
	t.Helper()
	data, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	var cs []container
	if err := json.Unmarshal(data, &cs); err != nil {
		t.Fatal(err)
	}
	return cs
}

func locals(t *testing.T, flags ...string) map[string]string {
	t.Helper()
	m := map[string]string{}
	for _, f := range flags {
		if err := addLocal(m, f); err != nil {
			t.Fatal(err)
		}
	}
	return m
}

func TestGoodFixtureComplies(t *testing.T) {
	cs := load(t)
	if len(cs) != 5 {
		t.Fatalf("fixture has %d containers", len(cs))
	}
	for _, c := range cs {
		if vs := check(c, locals(t, localBuild)); len(vs) > 0 {
			t.Errorf("%s: %v", c.name(), vs)
		}
	}
}

// TestEachViolation breaks one rule in one container of the good fixture
// and expects exactly that violation.
func TestEachViolation(t *testing.T) {
	const (
		orchestrator = 0
		caddy        = 1
		proxy        = 2
		postgres     = 3
		runtime      = 4
	)
	const other = "container:5a6b7c8d9e0f1a2b3c4d5e6f7a8b9c0d1e2f3a4b5c6d7e8f9a0b1c2d3e4f5a6b"
	limit := func(n int64) *int64 { return &n }
	for _, tc := range []struct {
		name   string
		target int
		mutate func(*container)
		local  []string
		rule   string
	}{
		{"image's default user", caddy, func(c *container) { c.Config.User = "" }, nil, "user"},
		{"uid 0", caddy, func(c *container) { c.Config.User = "0:1000" }, nil, "user"},
		{"root by name", caddy, func(c *container) { c.Config.User = "root" }, nil, "user"},
		{"group root", runtime, func(c *container) { c.Config.User = "65534:0" }, nil, "user"},
		// A uid alone takes the primary group from the image's passwd file.
		{"uid without a group", caddy, func(c *container) { c.Config.User = "1000" }, nil, "user"},
		{"uid with an empty group", caddy, func(c *container) { c.Config.User = "1000:" }, nil, "user"},
		{"empty uid", caddy, func(c *container) { c.Config.User = ":1000" }, nil, "user"},
		{"user by name", caddy, func(c *container) { c.Config.User = "nobody:nogroup" }, nil, "user"},
		{"group by name", caddy, func(c *container) { c.Config.User = "1000:users" }, nil, "user"},
		{"negative uid", caddy, func(c *container) { c.Config.User = "-1:1000" }, nil, "user"},
		{"uid 00", caddy, func(c *container) { c.Config.User = "00:1000" }, nil, "user"},
		{"uid 0000", runtime, func(c *container) { c.Config.User = "0000:65534" }, nil, "user"},
		{"uid +0", runtime, func(c *container) { c.Config.User = "+0:65534" }, nil, "user"},
		{"group 00", caddy, func(c *container) { c.Config.User = "1000:00" }, nil, "user"},
		{"group 0000", runtime, func(c *container) { c.Config.User = "65534:0000" }, nil, "user"},
		{"supplementary group root", proxy, func(c *container) { c.HostConfig.GroupAdd = []string{"984", "0"} }, nil, "user"},
		{"supplementary group 000", runtime, func(c *container) { c.HostConfig.GroupAdd = []string{"000"} }, nil, "user"},
		{"supplementary group by name", proxy, func(c *container) { c.HostConfig.GroupAdd = []string{"docker"} }, nil, "user"},
		{"writable root filesystem", caddy, func(c *container) { c.HostConfig.ReadonlyRootfs = false }, nil, "read-only"},
		{"capabilities kept", runtime, func(c *container) { c.HostConfig.CapDrop = nil }, nil, "cap-drop"},
		{"some capabilities dropped", runtime, func(c *container) { c.HostConfig.CapDrop = []string{"NET_RAW"} }, nil, "cap-drop"},
		{"capability added", caddy, func(c *container) { c.HostConfig.CapAdd = []string{"NET_BIND_SERVICE"} }, nil, "cap-add"},
		{"new privileges", proxy, func(c *container) { c.HostConfig.SecurityOpt = []string{"apparmor=docker-default"} }, nil, "no-new-privileges"},
		{"new privileges explicitly", proxy, func(c *container) { c.HostConfig.SecurityOpt = []string{"no-new-privileges:false"} }, nil, "no-new-privileges"},
		{"no pids limit", runtime, func(c *container) { c.HostConfig.PidsLimit = nil }, nil, "pids-limit"},
		{"unlimited pids", runtime, func(c *container) { c.HostConfig.PidsLimit = limit(-1) }, nil, "pids-limit"},
		{"zero pids limit", runtime, func(c *container) { c.HostConfig.PidsLimit = limit(0) }, nil, "pids-limit"},
		{"no memory limit", caddy, func(c *container) { c.HostConfig.Memory = 0 }, nil, "memory-limit"},
		{"privileged", runtime, func(c *container) { c.HostConfig.Privileged = true }, nil, "privileged"},
		{"host network", proxy, func(c *container) { c.HostConfig.NetworkMode = "host" }, nil, "host-network"},
		{"host network of the orchestrator", orchestrator, func(c *container) { c.HostConfig.NetworkMode = "host" }, []string{localBuild}, "host-network"},
		{"host pid namespace outside the orchestrator", caddy, func(c *container) { c.HostConfig.PidMode = "host" }, nil, "host-pid"},
		{"a runtime in the host pid namespace", runtime, func(c *container) { c.HostConfig.PidMode = "host" }, nil, "host-pid"},
		// Only caddy and litellm join another container's network namespace:
		// their sidecar's (network_mode: service:<name>-sidecar).
		{"another container's network namespace", postgres, func(c *container) { c.HostConfig.NetworkMode = other }, nil, "shared-network"},
		{"a runtime in another container's network namespace", runtime, func(c *container) { c.HostConfig.NetworkMode = other }, nil, "shared-network"},
		{"another container's pid namespace", caddy, func(c *container) { c.HostConfig.PidMode = other }, nil, "shared-pid"},
		{"the orchestrator in another container's pid namespace", orchestrator, func(c *container) { c.HostConfig.PidMode = other }, []string{localBuild}, "shared-pid"},
		{"host ipc namespace", postgres, func(c *container) { c.HostConfig.IpcMode = "host" }, nil, "host-ipc"},
		{"the orchestrator in the host ipc namespace", orchestrator, func(c *container) { c.HostConfig.IpcMode = "host" }, []string{localBuild}, "host-ipc"},
		{"another container's ipc namespace", caddy, func(c *container) { c.HostConfig.IpcMode = other }, nil, "shared-ipc"},
		{"host uts namespace", runtime, func(c *container) { c.HostConfig.UTSMode = "host" }, nil, "host-uts"},
		{"host user namespace", caddy, func(c *container) { c.HostConfig.UsernsMode = "host" }, nil, "host-userns"},
		{"image by tag", caddy, func(c *container) { c.Config.Image = "caddy:2.11.9-alpine" }, nil, "image"},
		{"local build not declared", orchestrator, func(*container) {}, nil, "image"},
		{"another local build", orchestrator, func(*container) {}, []string{"vramgate:test-1=sha256:" + strings.Repeat("9", 64)}, "image"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := load(t)[tc.target]
			tc.mutate(&c)
			vs := check(c, locals(t, tc.local...))
			if len(vs) != 1 || vs[0].rule != tc.rule || vs[0].container != c.name() {
				t.Fatalf("violations %v, want one of rule %s", vs, tc.rule)
			}
		})
	}
}

// TestSidecarNetworkNamespace: litellm, like caddy, runs in its sidecar's
// network namespace.
func TestSidecarNetworkNamespace(t *testing.T) {
	c := load(t)[1] // caddy, in its sidecar's namespace
	c.Name = "/vramgate-litellm-1"
	c.Config.Labels = map[string]string{serviceLabel: "litellm"}
	if vs := check(c, nil); len(vs) != 0 {
		t.Fatalf("litellm in its sidecar's network namespace: %v", vs)
	}
}

func TestImageByID(t *testing.T) {
	c := load(t)[0]
	c.Config.Image = c.Image // created from the image ID itself
	if vs := check(c, nil); len(vs) != 0 {
		t.Fatalf("an image by ID: %v", vs)
	}
	c.Config.Image = "sha256:" + strings.Repeat("9", 64)
	if vs := check(c, nil); len(vs) != 1 || vs[0].rule != "image" {
		t.Fatalf("an ID other than the running image's: %v", vs)
	}
}

func TestRun(t *testing.T) {
	good, err := os.ReadFile(fixture)
	if err != nil {
		t.Fatal(err)
	}
	bad := filepath.Join(t.TempDir(), "bad.json")
	cs := load(t)
	cs[1].HostConfig.Privileged = true
	cs[1].HostConfig.CapAdd = []string{"SYS_ADMIN"}
	data, _ := json.Marshal(cs)
	if err := os.WriteFile(bad, data, 0o600); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		args  []string
		stdin string
		code  int
		out   []string
	}{
		{"file", []string{"-local", localBuild, fixture}, "", 0, []string{"5 containers comply"}},
		// docker inspect run per container: arrays one after the other.
		{"stdin, several arrays", []string{"-local", localBuild}, string(good) + "\n" + string(good), 0, []string{"10 containers comply"}},
		{"violations", []string{"-local", localBuild, bad}, "", 1, []string{
			"vramgate-caddy-1: cap-add: adds SYS_ADMIN", "vramgate-caddy-1: privileged:", "2 violations in 5 containers",
		}},
		{"local build missing", []string{fixture}, "", 1, []string{"vramgate-vramgate-1: image:"}},
		{"bad JSON", nil, "{", 2, nil},
		{"no containers", nil, "[]", 2, nil},
		{"not an array", nil, `{"Name":"/x"}`, 2, nil},
		{"bad -local", []string{"-local", "vramgate:test"}, "[]", 2, nil},
		{"missing file", []string{filepath.Join(t.TempDir(), "none.json")}, "", 2, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var out, errOut bytes.Buffer
			code := run(tc.args, strings.NewReader(tc.stdin), &out, &errOut)
			if code != tc.code {
				t.Fatalf("exit %d, want %d\nstdout: %s\nstderr: %s", code, tc.code, out.String(), errOut.String())
			}
			for _, w := range tc.out {
				if !strings.Contains(out.String(), w) {
					t.Errorf("output lacks %q:\n%s", w, out.String())
				}
			}
			if tc.code == 2 && errOut.Len() == 0 {
				t.Error("exit 2 without a message")
			}
		})
	}
}
