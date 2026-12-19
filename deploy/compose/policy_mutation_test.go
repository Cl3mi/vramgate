package compose_test

import (
	"os"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// TestServicePolicyRejects proves that the policy check fails on dangerous
// settings: each case mutates an in-memory copy of compose.yaml.
func TestServicePolicyRejects(t *testing.T) {
	set := func(svc, key string, v any) func(map[string]any) {
		return func(services map[string]any) { services[svc].(map[string]any)[key] = v }
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"privileged", set("postgres", "privileged", true), "postgres: privileged"},
		{"cap_add", set("litellm", "cap_add", []any{"SYS_ADMIN"}), "litellm: cap_add"},
		{"network_mode", set("postgres", "network_mode", "host"), "postgres: network_mode"},
		{"network_mode of a service", set("vramgate", "network_mode", "service:litellm"), "vramgate: network_mode"},
		{"caddy-sidecar in another namespace", set("caddy-sidecar", "network_mode", "service:litellm"), "caddy-sidecar: network_mode"},
		{"litellm-sidecar on the host network", set("litellm-sidecar", "network_mode", "host"), "litellm-sidecar: network_mode"},
		{"ca on the host network", set("ca", "network_mode", "host"), "ca: network_mode"},
		{"sidecar not read-only", set("caddy-sidecar", "read_only", false), "caddy-sidecar: read_only"},
		{"sidecar as root", set("litellm-sidecar", "user", "0:0"), "litellm-sidecar: user"},
		{"sidecar pid host", set("litellm-sidecar", "pid", "host"), "litellm-sidecar: pid"},
		{"ipc host", set("caddy", "ipc", "host"), "caddy: ipc"},
		{"uts host", set("caddy", "uts", "host"), "caddy: uts"},
		{"userns host", set("caddy", "userns_mode", "host"), "caddy: userns_mode"},
		{"cgroup host", set("caddy", "cgroup", "host"), "caddy: cgroup"},
		{"pid host elsewhere", set("postgres", "pid", "host"), "postgres: pid"},
		{"pid of vramgate changed", set("vramgate", "pid", "container:x"), "vramgate: pid"},
		{"devices elsewhere", set("litellm", "devices", []any{"/dev/kmsg"}), "litellm: devices"},
		{"more devices on vramgate", set("vramgate", "devices", []any{"nvidia.com/gpu=all", "/dev/mem"}), "vramgate: devices"},
		{"gpus", set("litellm", "gpus", "all"), "litellm: gpus"},
		{"deploy reservations", set("litellm", "deploy", map[string]any{"resources": map[string]any{}}), "litellm: deploy"},
		{"seccomp unconfined", set("caddy", "security_opt", []any{"no-new-privileges:true", "seccomp=unconfined"}), "caddy: security_opt"},
		{"apparmor unconfined", set("caddy", "security_opt", []any{"no-new-privileges:true", "apparmor:unconfined"}), "caddy: security_opt"},
		{"label disable", set("caddy", "security_opt", []any{"no-new-privileges:true", "label:disable"}), "caddy: security_opt"},
		{"sysctls", set("caddy", "sysctls", map[string]any{"net.ipv4.ip_forward": 1}), "caddy: sysctls"},
		{"volumes_from", set("caddy", "volumes_from", []any{"vramgate"}), "caddy: volumes_from"},
		{"unknown key", set("caddy", "runtime", "runc"), "caddy: runtime"},
		{"docker socket elsewhere", set("litellm", "volumes", []any{"/var/run/docker.sock:/var/run/docker.sock:ro"}), "litellm: volume"},
		{"docker socket writable", set("docker-proxy", "volumes", []any{"/var/run/docker.sock:/var/run/docker.sock"}), "docker-proxy: volume"},
		{"group_add elsewhere", set("litellm", "group_add", []any{"967"}), "litellm: group_add"},
		{"root user", set("postgres", "user", "0:0"), "postgres: user"},
		{"not read-only", set("litellm", "read_only", false), "litellm: read_only"},
	}
	data, err := os.ReadFile("compose.yaml")
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var doc map[string]any
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			c.mutate(doc["services"].(map[string]any))
			mutated, err := yaml.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			got := policyViolations(t, mutated)
			for _, v := range got {
				if strings.HasPrefix(v, c.want) {
					return
				}
			}
			t.Errorf("no violation starting with %q; got %q", c.want, got)
		})
	}
}
