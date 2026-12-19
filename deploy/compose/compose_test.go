// Package compose_test checks the container policy of the compose stack
// (design §6.4) and its networks (§3.2) statically, from compose.yaml.
package compose_test

import (
	"maps"
	"os"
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
	var f composeFile
	if err := yaml.Unmarshal(data, &f); err != nil {
		t.Fatal(err)
	}
	return f
}

// localImage is the orchestrator image built by "make image".
const localImage = "${VRAMGATE_IMAGE:-vramgate:local}"

var pinned = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)

func TestServicePolicy(t *testing.T) {
	f := load(t)
	if len(f.Services) == 0 {
		t.Fatal("no services")
	}
	for name, s := range f.Services {
		if s.Image != localImage && !pinned.MatchString(s.Image) {
			t.Errorf("%s: image %q is not pinned by digest", name, s.Image)
		}
		if !s.ReadOnly {
			t.Errorf("%s: read_only is not set", name)
		}
		if !slices.Equal(s.CapDrop, []string{"ALL"}) {
			t.Errorf("%s: cap_drop %v, want [ALL]", name, s.CapDrop)
		}
		if !slices.Contains(s.SecurityOpt, "no-new-privileges:true") {
			t.Errorf("%s: security_opt %v lacks no-new-privileges:true", name, s.SecurityOpt)
		}
		if s.PidsLimit <= 0 {
			t.Errorf("%s: pids_limit is not set", name)
		}
		if s.MemLimit == "" {
			t.Errorf("%s: mem_limit is not set", name)
		}
		if uid, _, _ := strings.Cut(s.User, ":"); uid == "" || uid == "0" || uid == "root" {
			t.Errorf("%s: user %q is not a non-root user", name, s.User)
		}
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
	members := map[string][]string{
		"caddy":        {"edge", "control"},
		"litellm":      {"control"},
		"postgres":     {"control"},
		"vramgate":     {"control", "runtime", "docker-api"},
		"docker-proxy": {"docker-api"},
		"pull":         {"egress"},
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
