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
	"strconv"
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
	Networks    networks `yaml:"networks"`
	Command     []string `yaml:"command"`
	Tmpfs       []string `yaml:"tmpfs"`
}

// networks are the networks of a service, in the short (list) or long
// (map) syntax; names are sorted, attached holds the long syntax's settings.
type networks struct {
	names    []string
	attached map[string]attachment
}

type attachment struct {
	IPv4    string   `yaml:"ipv4_address"`
	Aliases []string `yaml:"aliases"`
}

func (n *networks) UnmarshalYAML(v *yaml.Node) error {
	if v.Kind == yaml.SequenceNode {
		if err := v.Decode(&n.names); err != nil {
			return err
		}
		slices.Sort(n.names)
		return nil
	}
	if err := v.Decode(&n.attached); err != nil {
		return err
	}
	n.names = slices.Sorted(maps.Keys(n.attached))
	return nil
}

type network struct {
	Name       string            `yaml:"name"`
	Internal   bool              `yaml:"internal"`
	DriverOpts map[string]string `yaml:"driver_opts"`
	IPAM       struct {
		Config []struct {
			Subnet string `yaml:"subnet"`
		} `yaml:"config"`
	} `yaml:"ipam"`
}

// subnet is the network's one fixed subnet, or "".
func (n network) subnet() string {
	if len(n.IPAM.Config) != 1 {
		return ""
	}
	return n.IPAM.Config[0].Subnet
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

// The orchestrator's and the ca tool's uid and gid (one account each).
const (
	vramgateUser = "${VRAMGATE_UID:?set VRAMGATE_UID in .env}:${VRAMGATE_GID:?set VRAMGATE_GID in .env}"
	vramgateGID  = "${VRAMGATE_GID:?set VRAMGATE_GID in .env}"
	caUser       = "${VRAMGATE_CA_UID:?set VRAMGATE_CA_UID in .env}:${VRAMGATE_CA_GID:?set VRAMGATE_CA_GID in .env}"
)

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
// GPU for nvidia-smi, docker-proxy the group of the Docker socket; Caddy and
// LiteLLM run in the network namespace of their mTLS sidecar (design §6.2),
// and the ca tool has no network.
var exceptions = map[string]map[string]any{
	"vramgate": {
		"pid":     "host",
		"devices": []any{"nvidia.com/gpu=all"},
	},
	"docker-proxy": {
		"group_add": []any{"${DOCKER_GID:?set DOCKER_GID in .env}"},
	},
	"caddy": {"network_mode": "service:caddy-sidecar"},
	// No DNS server for public names in Caddy's namespace (the embedded DNS
	// forwards them to its loopback, where nothing listens).
	"caddy-sidecar": {"dns": []any{"127.0.0.1"}},
	"litellm":       {"network_mode": "service:litellm-sidecar"},
	// The orchestrator's group, which the pki files get.
	"ca": {"network_mode": "none", "group_add": []any{vramgateGID}},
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
		// Numeric, both parts: a name is resolved in the image's passwd, and
		// a missing group takes the passwd entry's, root's unless the image
		// says otherwise. The primary group too must not be root's: it reads
		// what the image leaves to it (the Grafana image's own user is 472
		// in group 0).
		if !nonRootUser(s.User) {
			bad("%s: user %q is not a numeric non-root uid:gid", name, s.User)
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

// userPart is one part of a service's user: a number, a required variable
// (${VAR:?message}) or a variable with a numeric default (${VAR:-N}).
var userPart = regexp.MustCompile(`^(?:([0-9]+)|\$\{[A-Z][A-Z0-9_]*(?::\?[^}]*|:-([0-9]+))\})$`)

// splitUser splits uid:gid at the colon outside ${…}.
func splitUser(user string) (uid, gid string, ok bool) {
	depth := 0
	for i, r := range user {
		switch r {
		case '{':
			depth++
		case '}':
			depth--
		case ':':
			if depth == 0 {
				return user[:i], user[i+1:], true
			}
		}
	}
	return "", "", false
}

// userID is the number a part resolves to without settings (a literal or a
// default); known is false for a required variable, ok false if the part
// is neither.
func userID(part string) (n int, known, ok bool) {
	m := userPart.FindStringSubmatch(part)
	if m == nil {
		return 0, false, false
	}
	digits := m[1] + m[2] // at most one of them
	if digits == "" {
		return 0, false, true
	}
	n, err := strconv.Atoi(digits)
	return n, true, err == nil
}

// nonRootUser reports whether user is uid:gid with numeric parts, neither
// of them root's (0) as far as compose.yaml decides.
func nonRootUser(user string) bool {
	uid, gid, ok := splitUser(user)
	if !ok {
		return false
	}
	for _, part := range []string{uid, gid} {
		if n, known, ok := userID(part); !ok || known && n == 0 {
			return false
		}
	}
	return true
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

// The defaults of the edge network's fixed subnet and of the address Caddy
// binds on it.
const (
	edgeSubnet = "${VRAMGATE_EDGE_SUBNET:-10.231.88.0/24}"
	edgeIP     = "${VRAMGATE_EDGE_IP:-10.231.88.10}"
)

func TestNetworks(t *testing.T) {
	f := load(t)
	want := map[string]network{
		"edge":       {Name: "vramgate-edge"},
		"control":    {Name: "vramgate-control", Internal: true},
		"runtime":    {Name: "${VRAMGATE_RUNTIME_NETWORK:-vramgate-runtime}", Internal: true},
		"docker-api": {Name: "vramgate-docker-api", Internal: true},
		"egress":     {Name: "vramgate-egress"},
		"grafana":    {Name: "vramgate-grafana", Internal: true},
		"alerting":   {Name: "vramgate-alerting", Internal: true},
		// Alertmanager's way to the receiver of its notifications.
		"alert-egress": {Name: "vramgate-alert-egress"},
		// Tempo, its sidecar and Grafana.
		"tracing": {Name: "vramgate-tracing", Internal: true},
	}
	if got := slices.Sorted(maps.Keys(f.Networks)); !slices.Equal(got, slices.Sorted(maps.Keys(want))) {
		t.Errorf("networks %v, want %v", got, slices.Sorted(maps.Keys(want)))
	}
	for name, w := range want {
		got := f.Networks[name]
		if got.Name != w.Name || got.Internal != w.Internal {
			t.Errorf("network %s: name %q internal %v, want %q %v", name, got.Name, got.Internal, w.Name, w.Internal)
		}
		if sub := got.subnet(); (name == "edge") != (sub != "") || (name == "edge" && sub != edgeSubnet) {
			t.Errorf("network %s: subnet %q (only edge has one: %s)", name, sub, edgeSubnet)
		}
		// The edge network publishes ports but does not masquerade: nothing
		// in Caddy's namespace connects out.
		wantOpts := map[string]string(nil)
		if name == "edge" {
			wantOpts = map[string]string{"com.docker.network.bridge.enable_ip_masquerade": "false"}
		}
		if !maps.Equal(got.DriverOpts, wantOpts) {
			t.Errorf("network %s: driver_opts %v, want %v", name, got.DriverOpts, wantOpts)
		}
	}
	// Caddy and LiteLLM share the network namespace of their sidecars, the
	// ca tool has none (network_mode, checked by the policy and below).
	members := map[string][]string{
		"caddy":           nil,
		"caddy-sidecar":   {"control", "edge", "grafana"},
		"litellm":         nil,
		"litellm-sidecar": {"control"},
		"postgres":        {"control"},
		"vramgate":        {"control", "docker-api", "runtime"},
		"docker-proxy":    {"docker-api"},
		"pull":            {"egress"},
		"ca":              nil,
		// Internal only: Grafana has no way out (it phones home by default),
		// and the control network does not reach it: its network has only
		// Prometheus and Caddy's namespace.
		"prometheus": {"alerting", "control", "grafana"},
		"grafana":    {"grafana", "tracing"},
		// Tempo only on its own network: the orchestrator's spans come in
		// over mTLS through its sidecar, Grafana's queries on it directly.
		"tempo":         {"tracing"},
		"tempo-sidecar": {"control", "tracing"},
		// Prometheus' alerts in, notifications out; no other service is
		// on either network.
		"alertmanager": {"alert-egress", "alerting"},
	}
	if got := slices.Sorted(maps.Keys(f.Services)); !slices.Equal(got, slices.Sorted(maps.Keys(members))) {
		t.Fatalf("services %v, want %v", got, slices.Sorted(maps.Keys(members)))
	}
	for name, nets := range members {
		if got := f.Services[name].Networks.names; !slices.Equal(got, nets) {
			t.Errorf("%s: networks %v, want %v", name, got, nets)
		}
	}
	// vramgate attaches runtimes to the runtime network by its name.
	if !slices.Contains(f.Services["vramgate"].Command, "--runtime-network="+want["runtime"].Name) {
		t.Errorf("vramgate command %v lacks --runtime-network=%s", f.Services["vramgate"].Command, want["runtime"].Name)
	}
}

// TestCaddyBindsEdgeOnly: Caddy's sites listen only on the fixed edge
// address, which the caddy sidecar holds and Caddy is told; nothing on the
// control network reaches them (design §6.2).
func TestCaddyBindsEdgeOnly(t *testing.T) {
	f := load(t)
	var raw struct {
		Services map[string]struct {
			Environment map[string]string `yaml:"environment"`
		} `yaml:"services"`
	}
	data, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &raw); err != nil {
		t.Fatal(err)
	}
	if got := f.Services["caddy-sidecar"].Networks.attached["edge"].IPv4; got != edgeIP {
		t.Errorf("caddy-sidecar: edge ipv4_address %q, want %s", got, edgeIP)
	}
	if got := raw.Services["caddy"].Environment["VRAMGATE_EDGE_IP"]; got != edgeIP {
		t.Errorf("caddy: VRAMGATE_EDGE_IP %q, want %s", got, edgeIP)
	}
	caddyfile, err := os.ReadFile("caddy/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	sites := 0
	lines := strings.Split(string(caddyfile), "\n")
	for i, line := range lines {
		// A site block: a line at column 0 that opens a block and is not a
		// snippet "(name) {" or the global options "{".
		if !strings.HasSuffix(line, "{") || line == "{" || strings.HasPrefix(line, "(") || strings.HasPrefix(line, "\t") || strings.HasPrefix(line, "#") {
			continue
		}
		sites++
		if i+1 >= len(lines) || strings.TrimSpace(lines[i+1]) != "bind {$VRAMGATE_EDGE_IP}" {
			t.Errorf("Caddyfile site %q does not start with bind {$VRAMGATE_EDGE_IP}", line)
		}
	}
	if sites != 3 {
		t.Errorf("Caddyfile has %d sites, want 3 (:8443, :4001 and :13000)", sites)
	}
}

// caddyUpstreams returns the reverse_proxy upstreams of each site block of
// a Caddyfile (a line at column 0 that opens a block and is neither a
// snippet nor the global options), in order.
func caddyUpstreams(caddyfile string) map[string][]string {
	sites := map[string][]string{}
	site := ""
	for _, line := range strings.Split(caddyfile, "\n") {
		switch {
		case line == "}":
			site = ""
		case strings.HasSuffix(line, "{") && line != "{" && !strings.HasPrefix(line, "(") && !strings.HasPrefix(line, "\t") && !strings.HasPrefix(line, "#"):
			site = strings.TrimSpace(strings.TrimSuffix(line, "{"))
			sites[site] = nil
		case site != "":
			if f := strings.Fields(line); len(f) >= 2 && f[0] == "reverse_proxy" {
				sites[site] = append(sites[site], strings.TrimSuffix(f[1], "{"))
			}
		}
	}
	return sites
}

// wantUpstreams: the API and admin sites reach only the caddy sidecar (mTLS
// to LiteLLM), the Grafana site only Grafana; a changed upstream would
// expose another service on the host's loopback or the edge.
var wantUpstreams = map[string][]string{
	":8443":  {"127.0.0.1:14000", "127.0.0.1:14000", "127.0.0.1:14000", "127.0.0.1:14000"},
	":4001":  {"127.0.0.1:14000"},
	":13000": {"grafana:3000"},
}

// TestCaddyDocumentRoute: /v1/ocr has a matcher of its own on the raw path
// and a body limit that fits a document at vramgate's default limit (50
// MiB) as base64 in JSON: about 66.7 MiB.
func TestCaddyDocumentRoute(t *testing.T) {
	data, err := os.ReadFile("caddy/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	s := string(data)
	for _, want := range []string{
		"\t@ocr {\n\t\tmethod POST\n\t\texpression `{http.request.uri.path} == \"/v1/ocr\"`\n\t}",
		"\thandle @ocr {\n\t\trequest_body {\n\t\t\tmax_size 70MiB\n\t\t}\n\t\treverse_proxy 127.0.0.1:14000 {",
	} {
		if !strings.Contains(s, want) {
			t.Errorf("Caddyfile lacks %q", want)
		}
	}
	if strings.Contains(s, `"/ocr"`) {
		t.Error("Caddyfile routes /ocr (LiteLLM's alias of /v1/ocr)")
	}
}

func TestCaddyUpstreams(t *testing.T) {
	data, err := os.ReadFile("caddy/Caddyfile")
	if err != nil {
		t.Fatal(err)
	}
	got := caddyUpstreams(string(data))
	if !maps.EqualFunc(got, wantUpstreams, slices.Equal) {
		t.Errorf("Caddyfile upstreams %v, want %v", got, wantUpstreams)
	}
	// The check sees a changed upstream.
	for from, to := range map[string]string{
		"reverse_proxy grafana:3000 {":       "reverse_proxy prometheus:9090 {",
		"\treverse_proxy 127.0.0.1:14000\n}": "\treverse_proxy grafana:3000\n}",
	} {
		mutated := strings.Replace(string(data), from, to, 1)
		if mutated == string(data) {
			t.Fatalf("%q is not in the Caddyfile", from)
		}
		if maps.EqualFunc(caddyUpstreams(mutated), wantUpstreams, slices.Equal) {
			t.Errorf("the upstream check missed %q -> %q", from, to)
		}
	}
}

// TestTestOverlay: the compose test (test/compose/compose.test.yaml) runs
// compose.yaml's own commands; it may only drop vramgate's GPU access and
// rename the networks. Its GPU, budget and leaf lifetime settings go through
// the variables of vramgate's command.
func TestTestOverlay(t *testing.T) {
	data, err := os.ReadFile("../../test/compose/compose.test.yaml")
	if err != nil {
		t.Fatal(err)
	}
	var overlay struct {
		Services map[string]map[string]any `yaml:"services"`
		Networks map[string]map[string]any `yaml:"networks"`
		Rest     map[string]any            `yaml:",inline"`
	}
	if err := yaml.Unmarshal(data, &overlay); err != nil {
		t.Fatal(err)
	}
	if len(overlay.Rest) > 0 {
		t.Errorf("overlay sets %v", slices.Sorted(maps.Keys(overlay.Rest)))
	}
	if got := slices.Sorted(maps.Keys(overlay.Services)); !slices.Equal(got, []string{"vramgate"}) {
		t.Errorf("overlay changes services %v, want only vramgate", got)
	}
	if got := slices.Sorted(maps.Keys(overlay.Services["vramgate"])); !slices.Equal(got, []string{"devices", "pid"}) {
		t.Errorf("overlay changes vramgate's %v, want only devices and pid", got)
	}
	for name, n := range overlay.Networks {
		if got := slices.Sorted(maps.Keys(n)); !slices.Equal(got, []string{"name"}) {
			t.Errorf("overlay network %s sets %v, want only its name", name, got)
		}
	}
	// Every network gets a name of the run, so a test never joins a deployed
	// stack's; the runtime network's comes from VRAMGATE_RUNTIME_NETWORK.
	var want []string
	for name := range load(t).Networks {
		if name != "runtime" {
			want = append(want, name)
		}
	}
	if got := slices.Sorted(maps.Keys(overlay.Networks)); !slices.Equal(got, slices.Sorted(slices.Values(want))) {
		t.Errorf("overlay renames the networks %v, want %v", got, slices.Sorted(slices.Values(want)))
	}
}

// wiring pins the security-relevant settings of design §6.2 per service:
// the mTLS flags (each flag once, so no later one overrides it), the
// sidecar routes, the secrets, the mounts of the data directory and the
// root key directory, the network namespaces and the published ports.
type wiring struct {
	// flags are exact values of single-occurrence flags; routes the exact
	// --server/--client values of a sidecar, in order; allowed the only
	// flags the command may have (with flags and routes).
	flags   map[string]string
	routes  []string
	allowed []string
	// first is the subcommand the command starts with.
	first string
}

const (
	dataDir = "${VRAMGATE_DATA:?set VRAMGATE_DATA in .env}"
	caRoot  = "${VRAMGATE_CA_ROOT:?set VRAMGATE_CA_ROOT in .env}"
	// Prometheus' storage, outside the data directory: the orchestrator does
	// not mount it, and its root-key scan does not walk the TSDB.
	promData = "${VRAMGATE_PROMETHEUS_DATA:?set VRAMGATE_PROMETHEUS_DATA in .env}"
)

var wantWiring = map[string]wiring{
	"vramgate": {
		first: "serve",
		flags: map[string]string{
			"listen": "0.0.0.0:8090", "mtls": "required", "mtls-allow": "litellm,prometheus", "mtls-issue": "caddy,litellm,prometheus,tempo",
			// On unless set to empty (no colon: an empty value turns it off).
			"otlp-endpoint": "${VRAMGATE_OTLP_ENDPOINT-https://traces:4318}",
			"pki-dir":       dataDir + "/pki", "mtls-certs-dir": dataDir + "/certs",
			"runtime-network": "${VRAMGATE_RUNTIME_NETWORK:-vramgate-runtime}",
			"gpu":             "${VRAMGATE_GPU:-nvidia-smi}", "vram-budget-mib": "${VRAMGATE_VRAM_BUDGET_MIB:-0}",
			"runtime-gpu": "${VRAMGATE_RUNTIME_GPU:-true}", "mtls-leaf-ttl": "${VRAMGATE_LEAF_TTL:-168h}",
		},
		allowed: []string{"catalog", "store", "state", "admin-socket", "docker-host", "instance"},
	},
	"caddy-sidecar": {
		first:  "sidecar",
		flags:  map[string]string{"certs": "/certs"},
		routes: []string{"--client=127.0.0.1:14000=litellm:4443:litellm"},
	},
	"litellm-sidecar": {
		first:  "sidecar",
		flags:  map[string]string{"certs": "/certs"},
		routes: []string{"--server=0.0.0.0:4443=127.0.0.1:4000:caddy", "--client=127.0.0.1:18090=vramgate:8090:vramgate"},
	},
	// Tempo's way in: only the orchestrator's spans.
	"tempo-sidecar": {
		first:  "sidecar",
		flags:  map[string]string{"certs": "/certs"},
		routes: []string{"--server=0.0.0.0:4318=tempo:4318:vramgate"},
	},
	"ca": {
		first: "init",
		flags: map[string]string{
			"data-dir": dataDir, "pki-dir": dataDir + "/pki", "root-dir": caRoot,
			"passphrase-file": "/run/secrets/ca_passphrase", "root-passphrase-file": "/run/secrets/ca_root_passphrase",
		},
	},
}

// wantSecrets are the secrets of each service; the others get none.
var wantSecrets = map[string][]string{
	"litellm":  {"litellm_master_key", "litellm_salt_key", "postgres_password"},
	"postgres": {"postgres_password"},
	"vramgate": {"ca_passphrase"},
	"ca":       {"ca_passphrase", "ca_root_passphrase"},
	"grafana":  {"grafana_admin_password"},
	// The receiver's URL, which may carry a token.
	"alertmanager": {"alertmanager_webhook_url"},
}

// wantMounts are, per service, the mounts from the data directory, the
// root key directory or Prometheus' storage (source -> read-only); the
// others have none. Grafana gets no certificate directory.
var wantMounts = map[string]map[string]bool{
	"vramgate":        {dataDir: false},
	"caddy-sidecar":   {dataDir + "/certs/caddy": true},
	"litellm-sidecar": {dataDir + "/certs/litellm": true},
	"tempo-sidecar":   {dataDir + "/certs/tempo": true},
	"pull":            {dataDir + "/models": false},
	"ca":              {dataDir + "/pki": false, caRoot: false},
	"prometheus":      {dataDir + "/certs/prometheus": true, promData: false},
}

// wantEntrypoints are the only entrypoints; the orchestrator and the
// sidecars run the image's, so their flags are all in command.
// Caddy and LiteLLM start under follow-sidecar.sh, which stops them when
// their sidecar's namespace is gone.
var wantEntrypoints = map[string][]string{
	"caddy":   {"/bin/sh", "/etc/vramgate/follow-sidecar.sh"},
	"litellm": {"/bin/sh", "/etc/vramgate/follow-sidecar.sh", "/bin/sh", "/etc/litellm/entrypoint.sh"},
	"pull":    {"/vramgate", "models", "pull", "--catalog=/etc/vramgate/catalog.yaml", "--store=" + dataDir + "/models"},
	"ca":      {"/vramgate", "ca"},
}

// wantPorts: only the caddy sidecar publishes, the admin listener and
// Grafana (through Caddy) on the host's loopback only.
var wantPorts = map[string][]string{
	"caddy-sidecar": {
		"${VRAMGATE_HTTPS_PORT:-443}:8443", "127.0.0.1:${VRAMGATE_ADMIN_PORT:-4001}:4001",
		"127.0.0.1:${VRAMGATE_GRAFANA_PORT:-13000}:13000",
	},
}

// wantVolumes are the complete volume lists (source>target, ":ro" if
// read-only) of the services that need nothing beyond their own files:
// Prometheus its configuration, its certificate directory and its
// storage; Grafana its provisioning, the dashboards and its named volume.
var wantVolumes = map[string][]string{
	"prometheus": {
		"./prometheus/prometheus.yml>/etc/prometheus/prometheus.yml:ro",
		"./prometheus/rules.yml>/etc/prometheus/rules.yml:ro",
		dataDir + "/certs/prometheus>/certs:ro",
		promData + ">/prometheus",
	},
	"grafana": {
		"./grafana/provisioning>/etc/grafana/provisioning:ro",
		"./grafana/dashboards>/etc/grafana/dashboards:ro",
		"grafana-data>/var/lib/grafana",
	},
	// Tempo its configuration only (its storage is a tmpfs).
	"tempo": {"./tempo/tempo.yaml>/etc/tempo/tempo.yaml:ro"},
	// Alertmanager its configuration only (its storage is a tmpfs).
	"alertmanager": {
		"${VRAMGATE_ALERTMANAGER_CONFIG:-./alertmanager/alertmanager.yml}>/etc/alertmanager/alertmanager.yml:ro",
	},
}

// wantCommands are commands pinned whole. Prometheus: no lifecycle or admin
// API, no remote-write or OTLP receiver, retention in prometheus.yml.
var wantCommands = map[string][]string{
	// The image's command, which the entrypoint above replaces.
	"caddy": {"caddy", "run", "--config", "/etc/caddy/Caddyfile", "--adapter", "caddyfile"},
	// Alertmanager: no cluster (gossip) listener, which listens on all
	// addresses by default.
	"alertmanager": {
		"--config.file=/etc/alertmanager/alertmanager.yml",
		"--storage.path=/alertmanager",
		"--web.listen-address=0.0.0.0:9093",
		"--cluster.listen-address=",
	},
	"tempo": {"-config.file=/etc/tempo/tempo.yaml"},
	"prometheus": {
		"--config.file=/etc/prometheus/prometheus.yml",
		"--storage.tsdb.path=/prometheus",
		"--web.listen-address=0.0.0.0:9090",
	},
}

// serviceUsers are the accounts of their own of Caddy, LiteLLM and the
// socket proxy: not uid 1000 (often the first login), not 65534 (nobody,
// which host daemons use; also the runtimes' uid), not the orchestrator's,
// so that no host process of the same uid reads their environment (the
// master key, the database password) or their files through /proc.
var serviceUsers = map[string]string{
	"caddy":        "${VRAMGATE_CADDY_UID:-64180}:${VRAMGATE_CADDY_GID:-64180}",
	"litellm":      "${VRAMGATE_LITELLM_UID:-64181}:${VRAMGATE_LITELLM_GID:-64181}",
	"docker-proxy": "${VRAMGATE_DOCKER_PROXY_UID:-64182}:${VRAMGATE_DOCKER_PROXY_GID:-64182}",
	"alertmanager": "${VRAMGATE_ALERTMANAGER_UID:-64183}:${VRAMGATE_ALERTMANAGER_GID:-64183}",
	"tempo":        "${VRAMGATE_TEMPO_UID:-64184}:${VRAMGATE_TEMPO_GID:-64184}",
}

// grafanaUser is the Grafana image's own uid, with a group of the same
// number instead of the image's root group: not the orchestrator's uid,
// whose processes the orchestrator can reach through /proc (host PID
// namespace), and the owner of the named volume's copy of the image's
// /var/lib/grafana.
const grafanaUser = "472:472"

// wantGrafanaEnv is Grafana's whole environment, so that no setting comes
// back unnoticed. The keys are Grafana v13.4.0's (conf/defaults.ini).
var wantGrafanaEnv = map[string]string{
	"GF_LOG_MODE":                      "console",
	"GF_SECURITY_ADMIN_PASSWORD__FILE": "/run/secrets/grafana_admin_password",
	"GF_AUTH_ANONYMOUS_ENABLED":        "false",
	"GF_USERS_ALLOW_SIGN_UP":           "false",
	// Phone-home and outbound features, all off.
	"GF_ANALYTICS_REPORTING_ENABLED":           "false",
	"GF_ANALYTICS_CHECK_FOR_UPDATES":           "false",
	"GF_ANALYTICS_CHECK_FOR_PLUGIN_UPDATES":    "false",
	"GF_ANALYTICS_FEEDBACK_LINKS_ENABLED":      "false",
	"GF_SECURITY_DISABLE_GRAVATAR":             "true",
	"GF_NEWS_NEWS_FEED_ENABLED":                "false",
	"GF_PLUGINS_PREINSTALL_DISABLED":           "true",
	"GF_PLUGINS_PLUGIN_ADMIN_ENABLED":          "false",
	"GF_PLUGINS_PUBLIC_KEY_RETRIEVAL_DISABLED": "true",
	"GF_SNAPSHOTS_EXTERNAL_ENABLED":            "false",
	"GF_PUBLIC_DASHBOARDS_ENABLED":             "false",
	"GF_CLOUD_MIGRATION_ENABLED":               "false",
}

// volumeSpec is a volume entry as source>target, with ":ro" if read-only.
func volumeSpec(vol any) string {
	switch m := vol.(type) {
	case string:
		parts := strings.Split(m, ":")
		spec := parts[0]
		if len(parts) > 1 {
			spec += ">" + parts[1]
		}
		if len(parts) > 2 && parts[2] == "ro" {
			spec += ":ro"
		}
		return spec
	case map[string]any:
		spec := fmt.Sprintf("%v>%v", m["source"], m["target"])
		if ro, _ := m["read_only"].(bool); ro {
			spec += ":ro"
		}
		return spec
	}
	return fmt.Sprint(vol)
}

// wiringViolations checks the wiring of a compose file.
func wiringViolations(t *testing.T, raw []byte) []string {
	t.Helper()
	f := parse(t, raw)
	var doc struct {
		Services map[string]struct {
			Secrets     []string       `yaml:"secrets"`
			Volumes     []any          `yaml:"volumes"`
			Entrypoint  []string       `yaml:"entrypoint"`
			Environment map[string]any `yaml:"environment"`
			Healthcheck struct {
				Test []string `yaml:"test"`
			} `yaml:"healthcheck"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	var v []string
	bad := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }
	for name, w := range wantWiring {
		cmd := f.Services[name].Command
		if len(cmd) == 0 || cmd[0] != w.first {
			bad("%s: command %v, want %s first", name, cmd, w.first)
			continue
		}
		seen := map[string]string{}
		var routes []string
		for _, arg := range cmd[1:] {
			flag, value, ok := strings.Cut(strings.TrimLeft(arg, "-"), "=")
			switch {
			case !strings.HasPrefix(arg, "-") || !ok:
				bad("%s: argument %q is not -flag=value", name, arg)
			case flag == "server" || flag == "client":
				routes = append(routes, "--"+flag+"="+value)
			case seen[flag] != "":
				bad("%s: --%s given twice (%s, then %s)", name, flag, seen[flag], value)
			case w.flags[flag] == "" && !slices.Contains(w.allowed, flag):
				bad("%s: --%s=%s is not allowed", name, flag, value)
			default:
				seen[flag] = value
			}
		}
		for flag, want := range w.flags {
			if got := seen[flag]; got != want {
				bad("%s: --%s=%q, want %q", name, flag, got, want)
			}
		}
		if !slices.Equal(routes, w.routes) {
			bad("%s: routes %v, want %v", name, routes, w.routes)
		}
	}
	for name, s := range doc.Services {
		if got, want := slices.Sorted(slices.Values(s.Secrets)), wantSecrets[name]; !slices.Equal(got, want) {
			bad("%s: secrets %v, want %v", name, got, want)
		}
		if !slices.Equal(s.Entrypoint, wantEntrypoints[name]) {
			bad("%s: entrypoint %v, want %v", name, s.Entrypoint, wantEntrypoints[name])
		}
		mounts := map[string]bool{}
		var volumes []string
		for _, vol := range s.Volumes {
			volumes = append(volumes, volumeSpec(vol))
			if source, readOnly := mount(vol); strings.Contains(source, "${VRAMGATE_DATA") || strings.Contains(source, "${VRAMGATE_CA_ROOT") ||
				strings.Contains(source, "${VRAMGATE_PROMETHEUS_DATA") {
				mounts[source] = readOnly
			}
		}
		if want, ok := wantVolumes[name]; ok && !slices.Equal(volumes, want) {
			bad("%s: volumes %v, want %v", name, volumes, want)
		}
		if want, ok := wantCommands[name]; ok && !slices.Equal(f.Services[name].Command, want) {
			bad("%s: command %v, want %v", name, f.Services[name].Command, want)
		}
		if want := wantMounts[name]; !maps.Equal(mounts, want) {
			bad("%s: mounts %v, want %v", name, mounts, want)
		}
		if got := f.Services[name].Ports; !slices.Equal(got, wantPorts[name]) {
			bad("%s: ports %v, want %v", name, got, wantPorts[name])
		}
	}
	// Caddy and LiteLLM run in their sidecars' namespaces: present, not
	// just allowed (the policy checks the value if set).
	var modes struct {
		Services map[string]struct {
			NetworkMode string `yaml:"network_mode"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(raw, &modes); err != nil {
		t.Fatal(err)
	}
	for name, want := range map[string]string{"caddy": "service:caddy-sidecar", "litellm": "service:litellm-sidecar", "ca": "none"} {
		if got := modes.Services[name].NetworkMode; got != want {
			bad("%s: network_mode %q, want %q", name, got, want)
		}
	}
	// LiteLLM listens on its loopback only: the sidecar is the only way in.
	// Exactly one --host, 127.0.0.1, and nothing else that sets where it
	// listens (a later --host or a --port=/--host= form would win).
	c := f.Services["litellm"].Command
	hosts := 0
	for i, arg := range c {
		switch {
		case arg == "--host":
			hosts++
			if i == len(c)-1 || c[i+1] != "127.0.0.1" {
				bad("litellm: command %v, want --host 127.0.0.1", c)
			}
		case strings.HasPrefix(arg, "--host=") || strings.HasPrefix(arg, "-h") || strings.HasPrefix(arg, "--port=") ||
			strings.HasPrefix(arg, "--uds") || strings.HasPrefix(arg, "--fd"):
			bad("litellm: command %v sets where it listens with %q", c, arg)
		}
	}
	if hosts != 1 {
		bad("litellm: command %v has --host %d times, want once (127.0.0.1)", c, hosts)
	}
	// Caddy and LiteLLM are healthy only while their sidecar's health
	// listener answers in their own namespace: a sidecar restarted alone
	// (a new namespace) leaves them unhealthy instead of stranded.
	for _, name := range []string{"caddy", "litellm"} {
		test := strings.Join(doc.Services[name].Healthcheck.Test, " ")
		if !strings.Contains(test, "http://127.0.0.1:9901/healthz") {
			bad("%s: healthcheck %q does not probe its sidecar's 127.0.0.1:9901/healthz", name, test)
		}
	}
	// The sidecar's name on the control network, which the caddy sidecar
	// and the litellm leaf (DNS SAN litellm) use.
	if got := f.Services["litellm-sidecar"].Networks.attached["control"].Aliases; !slices.Equal(got, []string{"litellm"}) {
		bad("litellm-sidecar: control aliases %v, want [litellm]", got)
	}
	// The orchestrator's --otlp-endpoint host, which the tempo leaf does
	// not need as a DNS SAN (the identity is checked, not the name).
	if got := f.Services["tempo-sidecar"].Networks.attached["control"].Aliases; !slices.Equal(got, []string{"traces"}) {
		bad("tempo-sidecar: control aliases %v, want [traces]", got)
	}
	if a := f.Services["tempo-sidecar"].Networks.attached["tracing"].Aliases; len(a) > 0 {
		bad("tempo-sidecar: tracing aliases %v, want none", a)
	}
	// The sidecars read the key files as their owner, the orchestrator's
	// uid; the ca tool has a uid and gid of its own, so the root key
	// directory (0700) and key (0600) are its alone.
	for _, name := range []string{"vramgate", "caddy-sidecar", "litellm-sidecar", "tempo-sidecar"} {
		if s := f.Services[name]; s.Image != localImage || s.User != vramgateUser {
			bad("%s: image %q user %q, want %q", name, s.Image, s.User, vramgateUser)
		}
	}
	if u := f.Services["ca"].User; u != caUser {
		bad("ca: user %q, want %q", u, caUser)
	}
	// Prometheus reads its key (0600) as its owner, like the sidecars.
	if u := f.Services["prometheus"].User; u != vramgateUser {
		bad("prometheus: user %q, want %q", u, vramgateUser)
	}
	if u := f.Services["grafana"].User; u != grafanaUser {
		bad("grafana: user %q, want %q", u, grafanaUser)
	}
	for name, want := range serviceUsers {
		if u := f.Services[name].User; u != want {
			bad("%s: user %q, want %q", name, u, want)
		}
	}
	env := map[string]string{}
	for k, val := range doc.Services["grafana"].Environment {
		s, ok := val.(string)
		if !ok {
			bad("grafana: environment %s is %v (%T), want a quoted string", k, val, val)
		}
		env[k] = s
	}
	if !maps.Equal(env, wantGrafanaEnv) {
		for _, k := range slices.Sorted(maps.Keys(wantGrafanaEnv)) {
			if env[k] != wantGrafanaEnv[k] {
				bad("grafana: environment %s=%q, want %q", k, env[k], wantGrafanaEnv[k])
			}
		}
		for _, k := range slices.Sorted(maps.Keys(env)) {
			if _, ok := wantGrafanaEnv[k]; !ok {
				bad("grafana: environment %s=%q is not expected", k, env[k])
			}
		}
	}
	// Alertmanager's storage is a tmpfs of its own account (the image's
	// /alertmanager belongs to nobody).
	if got, want := f.Services["alertmanager"].Tmpfs, []string{
		"/alertmanager:uid=${VRAMGATE_ALERTMANAGER_UID:-64183},gid=${VRAMGATE_ALERTMANAGER_GID:-64183},mode=0700",
	}; !slices.Equal(got, want) {
		bad("alertmanager: tmpfs %v, want %v", got, want)
	}
	// Tempo's traces live on a bounded tmpfs of its own account: lost on a
	// restart, never on the host's disk.
	if got, want := f.Services["tempo"].Tmpfs, []string{
		"/var/tempo:uid=${VRAMGATE_TEMPO_UID:-64184},gid=${VRAMGATE_TEMPO_GID:-64184},mode=0700,size=512m",
	}; !slices.Equal(got, want) {
		bad("tempo: tmpfs %v, want %v", got, want)
	}
	// The ca tool sees the pki dir and the root key directory at their host
	// paths, so --data-dir checks the host's layout.
	for _, vol := range doc.Services["ca"].Volumes {
		if m, ok := vol.(map[string]any); !ok || m["source"] != m["target"] {
			bad("ca: volume %v is not mounted at its host path", vol)
		}
	}
	slices.Sort(v)
	return v
}

// TestMTLSWiring pins the wiring of design §6.2 (see wiring).
func TestMTLSWiring(t *testing.T) {
	data, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range wiringViolations(t, data) {
		t.Error(v)
	}
}

// TestServiceUsersAreTheirOwn: the defaults of Caddy's, LiteLLM's and the
// socket proxy's accounts differ from each other, from root, uid 1000, the
// images' own users (Postgres 70, Grafana 472) and nobody (65534, also the
// runtimes'), uids and gids alike; their variables are their own, never the
// orchestrator's or the ca tool's.
func TestServiceUsersAreTheirOwn(t *testing.T) {
	taken := map[int]string{0: "root", 1000: "the first login on many hosts", 70: "postgres", 472: "grafana", 65534: "nobody and the runtimes"}
	for _, name := range slices.Sorted(maps.Keys(serviceUsers)) {
		user := serviceUsers[name]
		if strings.Contains(user, "VRAMGATE_UID") || strings.Contains(user, "VRAMGATE_GID") || strings.Contains(user, "VRAMGATE_CA_") {
			t.Errorf("%s: user %q uses another account's variables", name, user)
		}
		uid, gid, _ := splitUser(user)
		u, uknown, _ := userID(uid)
		g, gknown, _ := userID(gid)
		if !uknown || !gknown || u != g {
			t.Errorf("%s: user %q: want a default uid and the same gid", name, user)
			continue
		}
		if other, ok := taken[u]; ok {
			t.Errorf("%s: default uid %d is %s's", name, u, other)
		}
		taken[u] = name
	}
}
