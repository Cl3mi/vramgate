package compose_test

import (
	"os"
	"slices"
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
		{"ca in the docker group", set("ca", "group_add", []any{"${DOCKER_GID:?set DOCKER_GID in .env}"}), "ca: group_add"},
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

// TestMTLSWiringRejects proves that the wiring check fails on a weakened
// mTLS posture, a leaked secret or mount, and a component outside its
// sidecar's namespace; each case mutates an in-memory copy of compose.yaml.
func TestMTLSWiringRejects(t *testing.T) {
	svc := func(services map[string]any, name string) map[string]any { return services[name].(map[string]any) }
	appendTo := func(name, key string, values ...any) func(map[string]any) {
		return func(services map[string]any) {
			s := svc(services, name)
			list, _ := s[key].([]any)
			s[key] = append(slices.Clone(list), values...)
		}
	}
	set := func(name, key string, v any) func(map[string]any) {
		return func(services map[string]any) { svc(services, name)[key] = v }
	}
	del := func(name, key string) func(map[string]any) {
		return func(services map[string]any) { delete(svc(services, name), key) }
	}
	replaceArg := func(name, from, to string) func(map[string]any) {
		return func(services map[string]any) {
			cmd := svc(services, name)["command"].([]any)
			for i, a := range cmd {
				if a == from {
					cmd[i] = to
				}
			}
		}
	}
	volume := func(source string, readOnly bool) map[string]any {
		return map[string]any{"type": "bind", "source": source, "target": "/x", "read_only": readOnly}
	}
	both := func(fs ...func(map[string]any)) func(map[string]any) {
		return func(services map[string]any) {
			for _, f := range fs {
				f(services)
			}
		}
	}
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"vramgate permissive after required", appendTo("vramgate", "command", "--mtls=permissive"), "vramgate: --mtls given twice"},
		{"vramgate allow-list widened later", appendTo("vramgate", "command", "--mtls-allow=caddy,litellm"), "vramgate: --mtls-allow given twice"},
		{"vramgate single-dash override", appendTo("vramgate", "command", "-mtls=permissive"), "vramgate: --mtls given twice"},
		{"vramgate two-word override", appendTo("vramgate", "command", "--mtls", "permissive"), "vramgate: argument"},
		{"vramgate mTLS off", replaceArg("vramgate", "--mtls=required", "--mtls=off"), "vramgate: --mtls="},
		{"vramgate allows caddy", replaceArg("vramgate", "--mtls-allow=litellm,prometheus", "--mtls-allow=caddy,litellm,prometheus"), "vramgate: --mtls-allow="},
		{"vramgate other passphrase file", appendTo("vramgate", "command", "--ca-passphrase-file=/run/secrets/ca_root_passphrase"), "vramgate: --ca-passphrase-file"},
		{"vramgate entrypoint", set("vramgate", "entrypoint", []any{"/vramgate", "serve", "--mtls=permissive"}), "vramgate: entrypoint"},
		{"vramgate without mTLS flags", set("vramgate", "command", []any{"serve"}), "vramgate: --"},
		{"litellm sidecar admits litellm too", both(
			replaceArg("litellm-sidecar", "--server=0.0.0.0:4443=127.0.0.1:4000:caddy", "--server=0.0.0.0:4443=127.0.0.1:4000:caddy,litellm"),
			appendTo("litellm-sidecar", "command", "--mtls=permissive")), "litellm-sidecar: "},
		{"litellm sidecar permissive", appendTo("litellm-sidecar", "command", "--mtls=permissive"), "litellm-sidecar: --mtls=permissive is not allowed"},
		{"caddy sidecar expects another identity", replaceArg("caddy-sidecar", "--client=127.0.0.1:14000=litellm:4443:litellm", "--client=127.0.0.1:14000=litellm:4443:vramgate"), "caddy-sidecar: routes"},
		{"extra sidecar route", appendTo("caddy-sidecar", "command", "--server=0.0.0.0:9443=127.0.0.1:8443:litellm"), "caddy-sidecar: routes"},
		{"ca passphrase for litellm", appendTo("litellm", "secrets", "ca_passphrase"), "litellm: secrets"},
		{"root passphrase for vramgate", appendTo("vramgate", "secrets", "ca_root_passphrase"), "vramgate: secrets"},
		{"vramgate without its passphrase", del("vramgate", "secrets"), "vramgate: secrets"},
		{"pull mounts the data directory", set("pull", "volumes", []any{volume(dataDir, false)}), "pull: mounts"},
		{"vramgate mounts the root key directory", appendTo("vramgate", "volumes", volume(caRoot, true)), "vramgate: mounts"},
		{"caddy sidecar reads litellm's key", appendTo("caddy-sidecar", "volumes", volume(dataDir+"/certs/litellm", true)), "caddy-sidecar: mounts"},
		{"sidecar certificates writable", set("litellm-sidecar", "volumes", []any{volume(dataDir+"/certs/litellm", false)}), "litellm-sidecar: mounts"},
		{"litellm mounts the pki", appendTo("litellm", "volumes", volume(dataDir+"/pki", true)), "litellm: mounts"},
		{"caddy in its own namespace", del("caddy", "network_mode"), "caddy: network_mode"},
		{"litellm in its own namespace", del("litellm", "network_mode"), "litellm: network_mode"},
		{"caddy publishes", set("caddy", "ports", []any{"8443:8443"}), "caddy: ports"},
		{"admin listener on every interface", set("caddy-sidecar", "ports", []any{"${VRAMGATE_HTTPS_PORT:-443}:8443", "4001:4001"}), "caddy-sidecar: ports"},
		{"ca as the orchestrator's uid", set("ca", "user", vramgateUser), "ca: user"},
		{"ca with the orchestrator's gid", set("ca", "user", "${VRAMGATE_CA_UID:?set VRAMGATE_CA_UID in .env}:${VRAMGATE_GID:?set VRAMGATE_GID in .env}"), "ca: user"},
		{"sidecar as the ca uid", set("litellm-sidecar", "user", caUser), "litellm-sidecar: image"},
		{"ca without --data-dir", replaceArg("ca", "--data-dir="+dataDir, "--passphrase-file=/run/secrets/ca_passphrase"), "ca: --"},
		{"ca root key directory at another path", set("ca", "volumes", []any{
			map[string]any{"type": "bind", "source": dataDir + "/pki", "target": dataDir + "/pki"},
			map[string]any{"type": "bind", "source": caRoot, "target": "/ca-root"}}), "ca: volume"},
		{"litellm host overridden later", appendTo("litellm", "command", "--host", "0.0.0.0"), "litellm: command"},
		{"litellm host in the = form", appendTo("litellm", "command", "--host=0.0.0.0"), "litellm: command"},
		{"litellm on a unix socket", appendTo("litellm", "command", "--uds", "/tmp/s"), "litellm: command"},
		{"litellm without --host", set("litellm", "command", []any{"--config", "/etc/litellm/config.yaml", "--port", "4000"}), "litellm: command"},
		{"caddy health without its sidecar", del("caddy", "healthcheck"), "caddy: healthcheck"},
		{"litellm health without its sidecar", set("litellm", "healthcheck", map[string]any{"test": []any{"CMD", "true"}}), "litellm: healthcheck"},
		{"litellm on every interface", set("litellm", "command", []any{"--config", "/etc/litellm/config.yaml", "--host", "0.0.0.0", "--port", "4000"}), "litellm: command"},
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
			got := wiringViolations(t, mutated)
			for _, v := range got {
				if strings.HasPrefix(v, c.want) {
					return
				}
			}
			t.Errorf("no violation starting with %q; got %q", c.want, got)
		})
	}
}
