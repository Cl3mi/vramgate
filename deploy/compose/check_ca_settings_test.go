package compose_test

import (
	"bytes"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// fakeGetent answers "getent passwd|group KEY..." from the files named by
// FAKE_PASSWD and FAKE_GROUP, by numeric id, exiting 2 when a key is not
// found, as getent does.
const fakeGetent = `#!/usr/bin/env bash
db=$1; shift
case $db in passwd) file=$FAKE_PASSWD ;; group) file=$FAKE_GROUP ;; *) exit 1 ;; esac
rc=0
for key; do
  line=$(awk -F: -v k="$key" '$3 == k { print; exit }' "$file")
  if [ -n "$line" ]; then printf '%s\n' "$line"; else rc=2; fi
done
exit $rc
`

// runCheckCASettings runs a copy of check-ca-settings.sh (so no .env of the
// checkout is read) with valid settings changed by env, the host's
// accounts replaced by passwd and group, and returns its exit status and
// stderr.
func runCheckCASettings(t *testing.T, env map[string]string, passwd, group string) (int, string) {
	t.Helper()
	dir := t.TempDir()
	script, err := os.ReadFile("check-ca-settings.sh")
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin")
	if err := os.Mkdir(bin, 0o755); err != nil {
		t.Fatal(err)
	}
	files := map[string]struct {
		data string
		mode os.FileMode
	}{
		"check-ca-settings.sh": {string(script), 0o755},
		"bin/getent":           {fakeGetent, 0o755},
		"passwd":               {passwd, 0o644},
		"group":                {group, 0o644},
	}
	for name, f := range files {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(f.data), f.mode); err != nil {
			t.Fatal(err)
		}
	}
	settings := map[string]string{
		"VRAMGATE_DATA":            filepath.Join(dir, "data"),
		"VRAMGATE_CA_ROOT":         filepath.Join(dir, "ca-root"),
		"VRAMGATE_PROMETHEUS_DATA": filepath.Join(dir, "prometheus"),
		"VRAMGATE_UID":             "1000",
		"VRAMGATE_GID":             "1000",
		"VRAMGATE_CA_UID":          "1001",
		"VRAMGATE_CA_GID":          "1001",
		"DOCKER_GID":               "967",
	}
	for k, v := range env {
		settings[k] = v
	}
	cmd := exec.Command(filepath.Join(dir, "check-ca-settings.sh"))
	cmd.Env = []string{
		"PATH=" + bin + ":" + os.Getenv("PATH"),
		"FAKE_PASSWD=" + filepath.Join(dir, "passwd"),
		"FAKE_GROUP=" + filepath.Join(dir, "group"),
	}
	for k, v := range settings {
		if v != "" {
			cmd.Env = append(cmd.Env, k+"="+v)
		}
	}
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	var exit *exec.ExitError
	switch err := cmd.Run(); {
	case errors.As(err, &exit):
		return exit.ExitCode(), stderr.String()
	case err != nil:
		t.Fatal(err)
	}
	return 0, stderr.String()
}

// TestCheckCASettingsAccounts: the uids and gids of Caddy, LiteLLM and the
// socket proxy are their own: no other setting's, no fixed one's (root,
// Postgres' 70, Grafana's 472, nobody's 65534), compared as numbers, and
// no account or group of the host has them unless it is vramgate's own
// (a name starting with vramgate): a daemon without a login can run
// processes as its uid as well.
func TestCheckCASettingsAccounts(t *testing.T) {
	const (
		system = "root:x:0:0::/root:/bin/bash\nnobody:x:65534:65534::/:/usr/sbin/nologin\n"
		groups = "root:x:0:\nnogroup:x:65534:\n"
	)
	cases := []struct {
		name          string
		env           map[string]string
		passwd, group string
		refuse        string // a part of the reason; "" accepts
	}{
		{name: "defaults, no account has them"},
		{
			name: "vramgate's own accounts and groups",
			passwd: "vramgate-caddy:x:64180:64180::/:/usr/sbin/nologin\nvramgate-litellm:x:64181:64181::/:/usr/sbin/nologin\n" +
				"vramgate-docker-proxy:x:64182:64182::/:/usr/sbin/nologin\nvramgate-alertmanager:x:64183:64183::/:/usr/sbin/nologin\n" +
				"vramgate-tempo:x:64184:64184::/:/usr/sbin/nologin\n",
			group: "vramgate-caddy:x:64180:\nvramgate-litellm:x:64181:\nvramgate-docker-proxy:x:64182:\nvramgate-alertmanager:x:64183:\nvramgate-tempo:x:64184:\n",
		},
		{name: "settings with leading zeros", env: map[string]string{"VRAMGATE_UID": "01000", "VRAMGATE_LITELLM_UID": "064181"}},
		{
			name:   "a daemon's account without a login",
			passwd: "systemd-oom:x:64181:64181::/:/usr/sbin/nologin\n",
			refuse: "VRAMGATE_LITELLM_UID (64181) is the account systemd-oom",
		},
		{
			name:   "a login account",
			passwd: "alice:x:64180:64180::/home/alice:/bin/bash\n",
			refuse: "VRAMGATE_CADDY_UID (64180) is the account alice",
		},
		{
			name:   "a name that only contains vramgate",
			passwd: "not-vramgate:x:64182:64182::/:/usr/sbin/nologin\n",
			refuse: "VRAMGATE_DOCKER_PROXY_UID (64182) is the account not-vramgate",
		},
		{
			name:   "another group",
			group:  "render:x:64182:\n",
			refuse: "VRAMGATE_DOCKER_PROXY_GID (64182) is the group render",
		},
		{name: "the orchestrator's uid", env: map[string]string{"VRAMGATE_LITELLM_UID": "1000"}, refuse: "is also VRAMGATE_UID's uid"},
		{name: "the orchestrator's uid with a leading zero", env: map[string]string{"VRAMGATE_UID": "01000", "VRAMGATE_LITELLM_UID": "1000"}, refuse: "is also VRAMGATE_UID's uid"},
		{name: "another service's uid", env: map[string]string{"VRAMGATE_LITELLM_UID": "64180"}, refuse: "is also VRAMGATE_CADDY_UID's uid"},
		{name: "Grafana's uid", env: map[string]string{"VRAMGATE_CADDY_UID": "472"}, refuse: "is also grafana's uid"},
		{name: "Postgres' gid", env: map[string]string{"VRAMGATE_CADDY_GID": "70"}, refuse: "is also postgres's gid"},
		{name: "Grafana's gid", env: map[string]string{"VRAMGATE_LITELLM_GID": "472"}, refuse: "is also grafana's gid"},
		{name: "nobody's gid", env: map[string]string{"VRAMGATE_DOCKER_PROXY_GID": "65534"}, refuse: "is also nobody's gid"},
		{name: "root's gid", env: map[string]string{"VRAMGATE_CADDY_GID": "000"}, refuse: "is also root's gid"},
		{name: "another service's gid", env: map[string]string{"VRAMGATE_LITELLM_GID": "64182"}, refuse: "is also"},
		{
			name:   "a daemon with Alertmanager's default uid",
			passwd: "ntfy:x:64183:64183::/:/usr/sbin/nologin\n",
			refuse: "VRAMGATE_ALERTMANAGER_UID (64183) is the account ntfy",
		},
		{name: "Alertmanager as the orchestrator", env: map[string]string{"VRAMGATE_ALERTMANAGER_UID": "1000"}, refuse: "is also VRAMGATE_UID's uid"},
		{name: "Tempo as Alertmanager", env: map[string]string{"VRAMGATE_TEMPO_GID": "64183"}, refuse: "VRAMGATE_TEMPO_GID (64183) is also"},
		{
			name:   "Tempo's default uid taken",
			passwd: "tempo:x:64184:64184::/:/usr/sbin/nologin\n",
			refuse: "VRAMGATE_TEMPO_UID (64184) is the account tempo",
		},
		{name: "Alertmanager as nobody, the image's user", env: map[string]string{"VRAMGATE_ALERTMANAGER_GID": "65534"}, refuse: "is also nobody's gid"},
		{name: "the Docker socket's gid", env: map[string]string{"VRAMGATE_CADDY_GID": "0967"}, refuse: "is also DOCKER_GID's gid"},
		{name: "the ca tool's uid as the orchestrator's, with a leading zero", env: map[string]string{"VRAMGATE_CA_UID": "01000"}, refuse: "must differ from VRAMGATE_UID/GID"},
		{name: "a uid that is not a number", env: map[string]string{"VRAMGATE_UID": "vramgate"}, refuse: "VRAMGATE_UID (vramgate) is not a number"},
		{name: "a service gid that is not a number", env: map[string]string{"VRAMGATE_CADDY_GID": "-1"}, refuse: "VRAMGATE_CADDY_GID (-1) is not a number"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			code, stderr := runCheckCASettings(t, c.env, system+c.passwd, groups+c.group)
			switch {
			case c.refuse == "" && code != 0:
				t.Fatalf("exit %d, want 0: %s", code, stderr)
			case c.refuse != "" && (code != 1 || !strings.Contains(stderr, c.refuse)):
				t.Fatalf("exit %d, %q; want 1 with %q", code, stderr, c.refuse)
			}
		})
	}
}
