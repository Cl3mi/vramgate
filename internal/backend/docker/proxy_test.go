package docker

import (
	"fmt"
	"maps"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync"
	"testing"

	"gopkg.in/yaml.v3"
)

// The compose stack reaches the Docker daemon through wollomatic/socket-proxy
// (deploy/compose/compose.yaml), which admits a request only if its path
// matches the regular expression of its method (-allowGET=…, anchored at
// both ends). fakeEngine records every request the tests of this package
// send, and TestMain checks each one against that allowlist after the run:
// a new Docker call fails here until the allowlist admits it. Only calls the
// tests make are checked, so every Docker call needs a test that makes it.

var composeFile = filepath.Join("..", "..", "..", "deploy", "compose", "compose.yaml")

var calls = struct {
	mu   sync.Mutex
	seen map[string]bool // "METHOD /path"
}{seen: map[string]bool{}}

func recordCall(r *http.Request) {
	calls.mu.Lock()
	defer calls.mu.Unlock()
	calls.seen[r.Method+" "+r.URL.Path] = true
}

// proxyAllowlist reads the docker-proxy rules of the compose file: method →
// anchored regular expression.
func proxyAllowlist() (map[string]*regexp.Regexp, error) {
	data, err := os.ReadFile(composeFile)
	if err != nil {
		return nil, err
	}
	var f struct {
		Services map[string]struct {
			Command []string `yaml:"command"`
		} `yaml:"services"`
	}
	if err := yaml.Unmarshal(data, &f); err != nil {
		return nil, fmt.Errorf("%s: %w", composeFile, err)
	}
	rules := map[string]*regexp.Regexp{}
	for _, arg := range f.Services["docker-proxy"].Command {
		flag, expr, ok := strings.Cut(arg, "=")
		method, isRule := strings.CutPrefix(flag, "-allow")
		if !ok || !isRule || method != strings.ToUpper(method) {
			continue // -allowfrom, -allowbindmountfrom and other flags
		}
		re, err := regexp.Compile("^(?:" + expr + ")$")
		if err != nil {
			return nil, fmt.Errorf("%s: %s: %w", composeFile, flag, err)
		}
		rules[method] = re
	}
	if len(rules) == 0 {
		return nil, fmt.Errorf("%s: no -allow<METHOD> rules for docker-proxy", composeFile)
	}
	return rules, nil
}

func allowed(rules map[string]*regexp.Regexp, method, path string) bool {
	re, ok := rules[method]
	return ok && re.MatchString(path)
}

// checkCalls returns an error naming every recorded call the socket proxy
// would refuse.
func checkCalls() error {
	rules, err := proxyAllowlist()
	if err != nil {
		return err
	}
	calls.mu.Lock()
	defer calls.mu.Unlock()
	var refused []string
	for _, c := range slices.Sorted(maps.Keys(calls.seen)) {
		method, path, _ := strings.Cut(c, " ")
		if !allowed(rules, method, path) {
			refused = append(refused, c)
		}
	}
	if len(refused) > 0 {
		return fmt.Errorf("the socket proxy of %s refuses these Docker API calls of the tests; update its -allow<METHOD> rules:\n  %s",
			composeFile, strings.Join(refused, "\n  "))
	}
	return nil
}

func TestMain(m *testing.M) {
	code := m.Run()
	if code == 0 {
		if err := checkCalls(); err != nil {
			fmt.Fprintln(os.Stderr, "FAIL:", err)
			code = 1
		}
	}
	os.Exit(code)
}

// TestSocketProxyAllowlist checks that the allowlist admits the calls this
// package makes and nothing else of the Docker API it was tried with.
func TestSocketProxyAllowlist(t *testing.T) {
	rules, err := proxyAllowlist()
	if err != nil {
		t.Fatal(err)
	}
	id := strings.Repeat("0123456789abcdef", 4)
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/" + apiVersion + "/containers/json"},
		{http.MethodGet, "/" + apiVersion + "/containers/" + id + "/json"},
		{http.MethodGet, "/" + apiVersion + "/containers/" + id + "/logs"},
		{http.MethodGet, "/" + apiVersion + "/images/ghcr.io/org/img@" + digest + "/json"},
		{http.MethodGet, "/" + apiVersion + "/images/127.0.0.1:5000/img@" + digest + "/json"},
		{http.MethodGet, "/" + apiVersion + "/containers/vramgate-compose-qwen2.5-0.5b-instruct/json"},
		{http.MethodPost, "/" + apiVersion + "/containers/create"},
		{http.MethodPost, "/" + apiVersion + "/containers/" + id + "/start"},
		{http.MethodPost, "/" + apiVersion + "/containers/" + id + "/stop"},
		{http.MethodPost, "/" + apiVersion + "/images/create"},
		{http.MethodDelete, "/" + apiVersion + "/containers/" + id},
	} {
		if !allowed(rules, c.method, c.path) {
			t.Errorf("refused: %s %s", c.method, c.path)
		}
	}
	for _, c := range []struct{ method, path string }{
		{http.MethodGet, "/_ping"},
		{http.MethodGet, "/" + apiVersion + "/info"},
		{http.MethodGet, "/" + apiVersion + "/version"},
		{http.MethodGet, "/" + apiVersion + "/events"},
		{http.MethodGet, "/" + apiVersion + "/images/json"},
		{http.MethodGet, "/" + apiVersion + "/networks"},
		{http.MethodGet, "/" + apiVersion + "/containers/" + id + "/archive"},
		{http.MethodGet, "/v1.57/containers/json"},
		{http.MethodPost, "/" + apiVersion + "/containers/" + id + "/exec"},
		{http.MethodPost, "/" + apiVersion + "/exec/" + id + "/start"},
		{http.MethodPost, "/" + apiVersion + "/containers/" + id + "/attach"},
		{http.MethodPost, "/" + apiVersion + "/containers/" + id + "/update"},
		{http.MethodPost, "/" + apiVersion + "/containers/" + id + "/kill"},
		{http.MethodPost, "/" + apiVersion + "/networks/create"},
		{http.MethodPost, "/" + apiVersion + "/volumes/create"},
		{http.MethodPost, "/" + apiVersion + "/build"},
		{http.MethodPost, "/" + apiVersion + "/images/" + id + "/push"},
		{http.MethodPut, "/" + apiVersion + "/containers/" + id + "/archive"},
		{http.MethodDelete, "/" + apiVersion + "/images/" + id},
		{http.MethodDelete, "/" + apiVersion + "/networks/" + id},
		{http.MethodHead, "/" + apiVersion + "/containers/json"},
		// Dot segments: the daemon cleans paths, these must not reach it.
		{http.MethodGet, "/" + apiVersion + "/containers/../json"},
		{http.MethodGet, "/" + apiVersion + "/containers/../info/json"},
		{http.MethodGet, "/" + apiVersion + "/images/../../info/json"},
		{http.MethodGet, "/" + apiVersion + "/images/ghcr.io/../../../info/json"},
		{http.MethodPost, "/" + apiVersion + "/containers/../start"},
		{http.MethodDelete, "/" + apiVersion + "/containers/.."},
	} {
		if allowed(rules, c.method, c.path) {
			t.Errorf("admitted: %s %s", c.method, c.path)
		}
	}
}
