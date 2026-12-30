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
		{"caddy-sidecar with a public DNS server", set("caddy-sidecar", "dns", []any{"1.1.1.1"}), "caddy-sidecar: dns"},
		{"dns elsewhere", set("vramgate", "dns", []any{"127.0.0.1"}), "vramgate: dns"},
		{"ca in the docker group", set("ca", "group_add", []any{"${DOCKER_GID:?set DOCKER_GID in .env}"}), "ca: group_add"},
		{"root user", set("postgres", "user", "0:0"), "postgres: user"},
		{"user without a group", set("postgres", "user", "70"), "postgres: user"},
		{"user by name", set("postgres", "user", "postgres:postgres"), "postgres: user"},
		{"group by name", set("postgres", "user", "70:postgres"), "postgres: user"},
		{"default uid root", set("caddy", "user", "${VRAMGATE_CADDY_UID:-0}:${VRAMGATE_CADDY_GID:-64180}"), "caddy: user"},
		{"default gid root", set("caddy", "user", "${VRAMGATE_CADDY_UID:-64180}:${VRAMGATE_CADDY_GID:-0}"), "caddy: user"},
		{"default by name", set("caddy", "user", "${VRAMGATE_CADDY_UID:-caddy}:${VRAMGATE_CADDY_GID:-64180}"), "caddy: user"},
		{"optional variable without a default", set("caddy", "user", "${VRAMGATE_CADDY_UID}:${VRAMGATE_CADDY_GID:-64180}"), "caddy: user"},
		{"not read-only", set("litellm", "read_only", false), "litellm: read_only"},
		{"prometheus as root", set("prometheus", "user", "0:0"), "prometheus: user"},
		{"prometheus on the host network", set("prometheus", "network_mode", "host"), "prometheus: network_mode"},
		{"prometheus not read-only", set("prometheus", "read_only", false), "prometheus: read_only"},
		{"prometheus without a pids limit", set("prometheus", "pids_limit", 0), "prometheus: pids_limit"},
		{"grafana with a capability", set("grafana", "cap_add", []any{"NET_BIND_SERVICE"}), "grafana: cap_add"},
		{"grafana as root", set("grafana", "user", "472:0"), "grafana: user"},
		{"grafana not read-only", set("grafana", "read_only", false), "grafana: read_only"},
		{"grafana unpinned", set("grafana", "image", "grafana/grafana:latest"), "grafana: image"},
		{"grafana without a memory limit", set("grafana", "mem_limit", ""), "grafana: mem_limit"},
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
	replaceVolume := func(name string, i int, v any) func(map[string]any) {
		return func(services map[string]any) { svc(services, name)["volumes"].([]any)[i] = v }
	}
	setEnv := func(name, key string, v any) func(map[string]any) {
		return func(services map[string]any) { svc(services, name)["environment"].(map[string]any)[key] = v }
	}
	delEnv := func(name, key string) func(map[string]any) {
		return func(services map[string]any) { delete(svc(services, name)["environment"].(map[string]any), key) }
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
		{"vramgate issues no prometheus leaf", replaceArg("vramgate", "--mtls-issue=caddy,litellm,prometheus,tempo", "--mtls-issue=caddy,litellm,tempo"), "vramgate: --mtls-issue="},
		{"vramgate issues no tempo leaf", replaceArg("vramgate", "--mtls-issue=caddy,litellm,prometheus,tempo", "--mtls-issue=caddy,litellm,prometheus"), "vramgate: --mtls-issue="},
		{"tracing that cannot be turned off", replaceArg("vramgate", "--otlp-endpoint=${VRAMGATE_OTLP_ENDPOINT-https://traces:4318}", "--otlp-endpoint=${VRAMGATE_OTLP_ENDPOINT:-https://traces:4318}"), "vramgate: --otlp-endpoint="},
		{"spans over plain HTTP", replaceArg("vramgate", "--otlp-endpoint=${VRAMGATE_OTLP_ENDPOINT-https://traces:4318}", "--otlp-endpoint=http://tempo:4318"), "vramgate: --otlp-endpoint="},
		{"tempo-sidecar lets litellm in", replaceArg("tempo-sidecar", "--server=0.0.0.0:4318=tempo:4318:vramgate", "--server=0.0.0.0:4318=tempo:4318:vramgate,litellm"), "tempo-sidecar: routes"},
		{"tempo published", set("tempo", "ports", []any{"127.0.0.1:3200:3200"}), "tempo: ports"},
		{"tempo storage on disk", set("tempo", "tmpfs", []any{}), "tempo: tmpfs"},
		{"tempo as the orchestrator", set("tempo", "user", "${VRAMGATE_UID:?set VRAMGATE_UID in .env}:${VRAMGATE_GID:?set VRAMGATE_GID in .env}"), "tempo: user"},
		{"tempo-sidecar reads another leaf", set("tempo-sidecar", "volumes", []any{map[string]any{"type": "bind", "source": "${VRAMGATE_DATA:?set VRAMGATE_DATA in .env}/certs/litellm", "target": "/certs", "read_only": true}}), "tempo-sidecar: mounts"},
		{"prometheus lifecycle API", appendTo("prometheus", "command", "--web.enable-lifecycle"), "prometheus: command"},
		{"prometheus admin API", appendTo("prometheus", "command", "--web.enable-admin-api"), "prometheus: command"},
		{"prometheus remote-write receiver", appendTo("prometheus", "command", "--web.enable-remote-write-receiver"), "prometheus: command"},
		{"prometheus retention by flag", appendTo("prometheus", "command", "--storage.tsdb.retention.time=1y"), "prometheus: command"},
		{"prometheus reads litellm's key", appendTo("prometheus", "volumes", volume(dataDir+"/certs/litellm", true)), "prometheus: mounts"},
		{"prometheus certificates writable", replaceVolume("prometheus", 2, volume(dataDir+"/certs/prometheus", false)), "prometheus: mounts"},
		{"prometheus mounts the data directory", appendTo("prometheus", "volumes", volume(dataDir, true)), "prometheus: mounts"},
		{"prometheus mounts another file", appendTo("prometheus", "volumes", "./litellm/prod.yaml:/x:ro"), "prometheus: volumes"},
		{"prometheus config writable", replaceVolume("prometheus", 0, map[string]any{"type": "bind", "source": "./prometheus/prometheus.yml", "target": "/etc/prometheus/prometheus.yml"}), "prometheus: volumes"},
		{"prometheus as nobody", set("prometheus", "user", "65534:65534"), "prometheus: user"},
		{"prometheus publishes", set("prometheus", "ports", []any{"9090:9090"}), "prometheus: ports"},
		{"prometheus with a secret", appendTo("prometheus", "secrets", "litellm_master_key"), "prometheus: secrets"},
		{"grafana reads a certificate directory", appendTo("grafana", "volumes", volume(dataDir+"/certs/prometheus", true)), "grafana: mounts"},
		{"grafana mounts the docker socket's group dir", appendTo("grafana", "volumes", "/var/lib/docker:/x:ro"), "grafana: volumes"},
		{"grafana gets the CA passphrase", appendTo("grafana", "secrets", "ca_passphrase"), "grafana: secrets"},
		{"grafana without its password", del("grafana", "secrets"), "grafana: secrets"},
		{"grafana anonymous", setEnv("grafana", "GF_AUTH_ANONYMOUS_ENABLED", "true"), "grafana: environment GF_AUTH_ANONYMOUS_ENABLED"},
		{"grafana reports usage", delEnv("grafana", "GF_ANALYTICS_REPORTING_ENABLED"), "grafana: environment GF_ANALYTICS_REPORTING_ENABLED"},
		{"grafana installs plugins", delEnv("grafana", "GF_PLUGINS_PREINSTALL_DISABLED"), "grafana: environment GF_PLUGINS_PREINSTALL_DISABLED"},
		{"grafana with an extra setting", setEnv("grafana", "GF_AUTH_ANONYMOUS_ORG_ROLE", "Admin"), "grafana: environment GF_AUTH_ANONYMOUS_ORG_ROLE"},
		{"grafana setting as a boolean", setEnv("grafana", "GF_AUTH_ANONYMOUS_ENABLED", false), "grafana: environment GF_AUTH_ANONYMOUS_ENABLED"},
		{"grafana as the orchestrator's uid", set("grafana", "user", vramgateUser), "grafana: user"},
		{"caddy as uid 1000", set("caddy", "user", "1000:1000"), "caddy: user"},
		{"caddy as the orchestrator's uid", set("caddy", "user", vramgateUser), "caddy: user"},
		{"litellm as nobody", set("litellm", "user", "65534:65534"), "litellm: user"},
		{"litellm as caddy's account", set("litellm", "user", serviceUsers["caddy"]), "litellm: user"},
		{"docker-proxy as nobody", set("docker-proxy", "user", "65534:65534"), "docker-proxy: user"},
		{"docker-proxy as the ca tool's account", set("docker-proxy", "user", caUser), "docker-proxy: user"},
		{"grafana publishes", set("grafana", "ports", []any{"3000:3000"}), "grafana: ports"},
		{"grafana listener on every interface", set("caddy-sidecar", "ports", []any{
			"${VRAMGATE_HTTPS_PORT:-443}:8443", "127.0.0.1:${VRAMGATE_ADMIN_PORT:-4001}:4001", "13000:13000"}), "caddy-sidecar: ports"},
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
