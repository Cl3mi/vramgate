// Package compose_test checks the container policy of the compose stack
// (design §6.4) and its networks (§3.2) statically, from compose.yaml.
package compose_test

import (
	"fmt"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

type service struct {
	Image       string   `yaml:"image"`
	User        string   `yaml:"user"`
	ReadOnly    bool     `yaml:"read_only"`
	CapDrop     []string `yaml:"cap_drop"`
	SecurityOpt []string `yaml:"security_opt"`
	PidsLimit   int      `yaml:"pids_limit"`
	MemLimit    string   `yaml:"mem_limit"`
	Ports       []string `yaml:"ports"`
	Networks    []string `yaml:"networks"`
	Command     []string `yaml:"command"`
}

type network struct {
	Name     string `yaml:"name"`
	Internal bool   `yaml:"internal"`
}

type composeFile struct {
	Services map[string]service `yaml:"services"`
	Networks map[string]network `yaml:"networks"`
}

func load(t *testing.T) composeFile {
	t.Helper()
	data, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	return parse(t, data)
}

func parse(t *testing.T, data []byte) composeFile {
	t.Helper()
	var f composeFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// localImage is the orchestrator image built by "make image".
const localImage = "${VRAMGATE_IMAGE:-vramgate:local}"

var pinned = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

// serviceKeys are the keys any service may set. Every other key fails the
// policy, among them privileged, cap_add, network_mode, ipc, uts,
// userns_mode, cgroup, gpus, deploy, sysctls and volumes_from: a new key
// needs a deliberate entry here.
var serviceKeys = map[string]bool{
	"image": true, "restart": true, "user": true, "read_only": true,
	"cap_drop": true, "security_opt": true, "pids_limit": true, "mem_limit": true,
	"shm_size": true, "tmpfs": true, "environment": true, "volumes": true,
	"secrets": true, "ports": true, "networks": true, "depends_on": true,
	"entrypoint": true, "command": true, "healthcheck": true,
	"stop_grace_period": true, "profiles": true,
}

// exceptions are the keys that only one service may set, each with its only
// allowed value (design §6.4): vramgate needs the host PID namespace and the
// GPU for nvidia-smi, docker-proxy the group of the Docker socket; each mTLS
// sidecar joins the network namespace of the one service it serves (design
// §6.2), and the ca tool has no network.
var exceptions = map[string]map[string]any{
	"vramgate": {
		"pid":     "host",
		"devices": []any{"nvidia.com/gpu=all"},
	},
	"docker-proxy": {
		"group_add": []any{"${DOCKER_GID:?set DOCKER_GID in .env}"},
	},
	"caddy-sidecar":   {"network_mode": "service:caddy"},
	"litellm-sidecar": {"network_mode": "service:litellm"},
	"ca":              {"network_mode": "none"},
}

// policyViolations checks the container policy of every service in a
// compose file; each violation starts with "<service>: <key>".
func policyViolations(t *testing.T, data []byte) []string {
	t.Helper()
	f := parse(t, data)
	var raw struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if len(f.Services) == 0 {
		return []string{"no services"}
	}
	var v []string
	bad := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }
	for name, s := range f.Services {
		for _, key := range slices.Sorted(maps.Keys(raw.Services[name])) {
			value := raw.Services[name][key]
			if want, ok := exceptions[name][key]; ok {
				if !reflect.DeepEqual(value, want) {
					bad("%s: %s %v, want %v", name, key, value, want)
				}
			} else if !serviceKeys[key] {
				bad("%s: %s is not allowed", name, key)
			}
		}
		if s.Image != localImage && !pinned.MatchString(s.Image) {
			bad("%s: image %q is not pinned by digest", name, s.Image)
		}
		if !s.ReadOnly {
			bad("%s: read_only is not set", name)
		}
		if !slices.Equal(s.CapDrop, []string{"ALL"}) {
			bad("%s: cap_drop %v, want [ALL]", name, s.CapDrop)
		}
		// Exactly this: no seccomp, AppArmor or SELinux opt-outs.
		if !slices.Equal(s.SecurityOpt, []string{"no-new-privileges:true"}) {
			bad("%s: security_opt %v, want [no-new-privileges:true]", name, s.SecurityOpt)
		}
		if s.PidsLimit <= 0 {
			bad("%s: pids_limit is not set", name)
		}
		if s.MemLimit == "" {
			bad("%s: mem_limit is not set", name)
		}
		if uid, _, _ := strings.Cut(s.User, ":"); uid == "" || uid == "0" || uid == "root" {
			bad("%s: user %q is not a non-root user", name, s.User)
		}
		volumes, _ := raw.Services[name]["volumes"].([]any)
		for _, vol := range volumes {
			if source, readOnly := mount(vol); strings.Contains(source, "docker.sock") && (name != "docker-proxy" || !readOnly) {
				bad("%s: volume %v mounts the Docker socket (only docker-proxy may, read-only)", name, vol)
			}
		}
	}
	slices.Sort(v)
	return v
}

// mount returns the source of a volume entry in short or long syntax and
// whether it is mounted read-only.
func mount(vol any) (source string, readOnly bool) {
	switch m := vol.(type) {
	case string:
		return m, strings.HasSuffix(m, ":ro")
	case map[string]any:
		source, _ = m["source"].(string)
		readOnly, _ = m["read_only"].(bool)
		return source, readOnly
	}
	return fmt.Sprint(vol), false
}

func TestServicePolicy(t *testing.T) {
	data, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range policyViolations(t, data) {
		t.Error(v)
	}
}

func TestNetworks(t *testing.T) {
	f := load(t)
	want := map[string]network{
		"edge":       {Name: "vramgate-edge"},
		"control":    {Name: "vramgate-control", Internal: true},
		"runtime":    {Name: "vramgate-runtime", Internal: true},
		"docker-api": {Name: "vramgate-docker-api", Internal: true},
		"egress":     {Name: "vramgate-egress"},
	}
	if !maps.Equal(f.Networks, want) {
		t.Errorf("networks %+v, want %+v", f.Networks, want)
	}
	// The sidecars share the network namespace of caddy and litellm, the ca
	// tool has none (network_mode, checked by the policy).
	members := map[string][]string{
		"caddy":           {"edge", "control"},
		"caddy-sidecar":   nil,
		"litellm":         {"control"},
		"litellm-sidecar": nil,
		"postgres":        {"control"},
		"vramgate":        {"control", "runtime", "docker-api"},
		"docker-proxy":    {"docker-api"},
		"pull":            {"egress"},
		"ca":              nil,
	}
	if got := slices.Sorted(maps.Keys(f.Services)); !slices.Equal(got, slices.Sorted(maps.Keys(members))) {
		t.Fatalf("services %v, want %v", got, slices.Sorted(maps.Keys(members)))
	}
	for name, nets := range members {
		if got := f.Services[name].Networks; !slices.Equal(got, nets) {
			t.Errorf("%s: networks %v, want %v", name, got, nets)
		}
	}
	// vramgate attaches runtimes to the runtime network by its name.
	if !slices.Contains(f.Services["vramgate"].Command, "--runtime-network="+want["runtime"].Name) {
		t.Errorf("vramgate command %v lacks --runtime-network=%s", f.Services["vramgate"].Command, want["runtime"].Name)
	}
}

func TestOnlyCaddyPublishesPorts(t *testing.T) {
	f := load(t)
	for name, s := range f.Services {
		if name != "caddy" && len(s.Ports) > 0 {
			t.Errorf("%s publishes %v", name, s.Ports)
		}
	}
	want := []string{"${VRAMGATE_HTTPS_PORT:-443}:8443", "127.0.0.1:${VRAMGATE_ADMIN_PORT:-4001}:4001"}
	if got := f.Services["caddy"].Ports; !slices.Equal(got, want) {
		t.Errorf("caddy ports %v, want %v (the admin listener on loopback only)", got, want)
	}
}

// TestMTLSWiring pins the mTLS of design §6.2: vramgate requires client
// certificates and issues the sidecars' leaves; each sidecar runs as
// vramgate's user (the owner of the 0640 key files) and mounts only its own
// certificate directory, read-only.
func TestMTLSWiring(t *testing.T) {
	data, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	f := parse(t, data)
	var raw struct {
		Services map[string]map[string]any `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	vg := f.Services["vramgate"]
	for _, flag := range []string{"--mtls=required", "--mtls-issue=caddy,litellm", "--mtls-allow=litellm,prometheus"} {
		if !slices.Contains(vg.Command, flag) {
			t.Errorf("vramgate command lacks %s", flag)
		}
	}
	for _, svc := range []string{"caddy", "litellm"} {
		name := svc + "-sidecar"
		s := f.Services[name]
		if s.Image != localImage || s.User != vg.User {
			t.Errorf("%s: image %q user %q, want vramgate's %q %q", name, s.Image, s.User, localImage, vg.User)
		}
		if len(s.Command) == 0 || s.Command[0] != "sidecar" || !slices.Contains(s.Command, "--certs=/certs") {
			t.Errorf("%s: command %v, want sidecar --certs=/certs ...", name, s.Command)
		}
		volumes, _ := raw.Services[name]["volumes"].([]any)
		want := "${VRAMGATE_DATA:?set VRAMGATE_DATA in .env}/certs/" + svc
		if len(volumes) != 1 {
			t.Errorf("%s: volumes %v, want only %s", name, volumes, want)
			continue
		}
		if source, readOnly := mount(volumes[0]); source != want || !readOnly {
			t.Errorf("%s: volume %v, want %s read-only", name, volumes[0], want)
		}
	}
	// The sidecar is the only way in: LiteLLM listens on its loopback.
	if c := f.Services["litellm"].Command; !slices.Contains(c, "--host") || slices.Index(c, "--host") == len(c)-1 || c[slices.Index(c, "--host")+1] != "127.0.0.1" {
		t.Errorf("litellm command %v, want --host 127.0.0.1", c)
	}
}
