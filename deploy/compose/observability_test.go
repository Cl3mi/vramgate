package compose_test

import (
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"

	"gopkg.in/yaml.v3"
)

// promConfig is the part of prometheus.yml the tests read; rest holds the
// other top-level keys.
type promConfig struct {
	RuleFiles []string `yaml:"rule_files"`
	Storage   struct {
		TSDB struct {
			Retention struct {
				Time string `yaml:"time"`
				Size string `yaml:"size"`
			} `yaml:"retention"`
		} `yaml:"tsdb"`
	} `yaml:"storage"`
	Alerting struct {
		Alertmanagers []struct {
			StaticConfigs []struct {
				Targets []string `yaml:"targets"`
			} `yaml:"static_configs"`
			Rest map[string]any `yaml:",inline"`
		} `yaml:"alertmanagers"`
		Rest map[string]any `yaml:",inline"`
	} `yaml:"alerting"`
	ScrapeConfigs []struct {
		JobName       string `yaml:"job_name"`
		Scheme        string `yaml:"scheme"`
		MetricsPath   string `yaml:"metrics_path"`
		StaticConfigs []struct {
			Targets []string `yaml:"targets"`
		} `yaml:"static_configs"`
		TLSConfig map[string]any `yaml:"tls_config"`
		Rest      map[string]any `yaml:",inline"`
	} `yaml:"scrape_configs"`
	Global map[string]any `yaml:"global"`
	Rest   map[string]any `yaml:",inline"`
}

// prometheusViolations checks prometheus.yml: two scrape jobs, the
// orchestrator over mTLS with the certificate files of its own directory
// and the orchestrator's name, and Alertmanager's metrics; alerts to
// Alertmanager; nothing else (no remote write, no other scrape target or
// Alertmanager, no TLS opt-out); the rule file and retention in the file.
func prometheusViolations(t *testing.T, data []byte) []string {
	t.Helper()
	var c promConfig
	if err := yaml.Unmarshal(data, &c); err != nil {
		t.Fatal(err)
	}
	var v []string
	bad := func(format string, args ...any) { v = append(v, fmt.Sprintf(format, args...)) }
	if len(c.Rest) > 0 {
		bad("prometheus.yml: top-level %v (only global, rule_files, storage, alerting, scrape_configs)", slices.Sorted(maps.Keys(c.Rest)))
	}
	alertmanager := []string{"alertmanager:9093"}
	if a := c.Alerting; len(a.Rest) > 0 || len(a.Alertmanagers) != 1 || len(a.Alertmanagers[0].Rest) > 0 ||
		len(a.Alertmanagers[0].StaticConfigs) != 1 || !slices.Equal(a.Alertmanagers[0].StaticConfigs[0].Targets, alertmanager) {
		bad("prometheus.yml: alerting %+v, want exactly the alertmanager %v", a, alertmanager)
	}
	if !slices.Equal(c.RuleFiles, []string{"rules.yml"}) {
		bad("prometheus.yml: rule_files %v, want [rules.yml]", c.RuleFiles)
	}
	// A year and more of trends, bounded by size (README.md, Observability).
	if r := c.Storage.TSDB.Retention; r.Time != "400d" || r.Size != "10GB" {
		bad("prometheus.yml: storage.tsdb.retention %+v, want 400d and 10GB", r)
	}
	if len(c.ScrapeConfigs) != 2 {
		bad("prometheus.yml: %d scrape configs, want 2 (vramgate, alertmanager)", len(c.ScrapeConfigs))
		return v
	}
	// Alertmanager's own metrics: plain HTTP on the alerting network, which
	// only Prometheus and Alertmanager share.
	if am := c.ScrapeConfigs[1]; am.JobName != "alertmanager" || am.Scheme != "" || am.MetricsPath != "" || am.TLSConfig != nil ||
		len(am.Rest) > 0 || len(am.StaticConfigs) != 1 || !slices.Equal(am.StaticConfigs[0].Targets, alertmanager) {
		bad("prometheus.yml: second job %+v, want alertmanager with the target %v and nothing else", am, alertmanager)
	}
	s := c.ScrapeConfigs[0]
	if s.JobName != "vramgate" || s.Scheme != "https" || s.MetricsPath != "/metrics" {
		bad("prometheus.yml: job %q scheme %q path %q, want vramgate https /metrics", s.JobName, s.Scheme, s.MetricsPath)
	}
	if len(s.StaticConfigs) != 1 || !slices.Equal(s.StaticConfigs[0].Targets, []string{"vramgate:8090"}) {
		bad("prometheus.yml: targets %v, want [vramgate:8090]", s.StaticConfigs)
	}
	if len(s.Rest) > 0 {
		bad("prometheus.yml: scrape config sets %v", slices.Sorted(maps.Keys(s.Rest)))
	}
	wantTLS := map[string]any{
		"ca_file": "/certs/current/ca.pem", "cert_file": "/certs/current/cert.pem", "key_file": "/certs/current/key.pem",
		"server_name": "vramgate", "min_version": "TLS13",
	}
	if !maps.Equal(s.TLSConfig, wantTLS) {
		bad("prometheus.yml: tls_config %v, want %v", s.TLSConfig, wantTLS)
	}
	return v
}

func TestPrometheusConfig(t *testing.T) {
	data, err := os.ReadFile("prometheus/prometheus.yml")
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range prometheusViolations(t, data) {
		t.Error(v)
	}
}

// TestPrometheusConfigRejects proves the check fails on weakened variants.
func TestPrometheusConfigRejects(t *testing.T) {
	data, err := os.ReadFile("prometheus/prometheus.yml")
	if err != nil {
		t.Fatal(err)
	}
	job := func(doc map[string]any) map[string]any { return doc["scrape_configs"].([]any)[0].(map[string]any) }
	tlsOf := func(doc map[string]any) map[string]any { return job(doc)["tls_config"].(map[string]any) }
	cases := []struct {
		name   string
		mutate func(map[string]any)
		want   string
	}{
		{"remote write", func(d map[string]any) { d["remote_write"] = []any{map[string]any{"url": "https://example.com"}} }, "prometheus.yml: top-level"},
		{"plain http", func(d map[string]any) { job(d)["scheme"] = "http" }, "prometheus.yml: job"},
		{"skip verify", func(d map[string]any) { tlsOf(d)["insecure_skip_verify"] = true }, "prometheus.yml: tls_config"},
		{"another key", func(d map[string]any) { tlsOf(d)["key_file"] = "/certs/litellm/current/key.pem" }, "prometheus.yml: tls_config"},
		{"another target", func(d map[string]any) {
			job(d)["static_configs"] = []any{map[string]any{"targets": []any{"vramgate:8090", "litellm:4443"}}}
		}, "prometheus.yml: targets"},
		{"a third job", func(d map[string]any) {
			d["scrape_configs"] = append(d["scrape_configs"].([]any), map[string]any{"job_name": "x"})
		}, "prometheus.yml: 3 scrape configs"},
		{"another target of the alertmanager job", func(d map[string]any) {
			d["scrape_configs"].([]any)[1].(map[string]any)["static_configs"] = []any{map[string]any{"targets": []any{"litellm:4000"}}}
		}, "prometheus.yml: second job"},
		{"a proxy for the alertmanager job", func(d map[string]any) {
			d["scrape_configs"].([]any)[1].(map[string]any)["proxy_url"] = "http://proxy:3128"
		}, "prometheus.yml: second job"},
		{"another alertmanager", func(d map[string]any) {
			d["alerting"] = map[string]any{"alertmanagers": []any{map[string]any{"static_configs": []any{map[string]any{"targets": []any{"example.com:9093"}}}}}}
		}, "prometheus.yml: alerting"},
		{"alert relabeling", func(d map[string]any) {
			d["alerting"].(map[string]any)["alert_relabel_configs"] = []any{map[string]any{"action": "drop"}}
		}, "prometheus.yml: alerting"},
		{"no alertmanager", func(d map[string]any) { delete(d, "alerting") }, "prometheus.yml: alerting"},
		{"no retention", func(d map[string]any) { delete(d, "storage") }, "prometheus.yml: storage"},
		{"proxy", func(d map[string]any) { job(d)["proxy_url"] = "http://proxy:3128" }, "prometheus.yml: scrape config sets"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			var doc map[string]any
			if err := yaml.Unmarshal(data, &doc); err != nil {
				t.Fatal(err)
			}
			c.mutate(doc)
			mutated, err := yaml.Marshal(doc)
			if err != nil {
				t.Fatal(err)
			}
			got := prometheusViolations(t, mutated)
			if !slices.ContainsFunc(got, func(v string) bool { return strings.HasPrefix(v, c.want) }) {
				t.Errorf("no violation starting with %q; got %q", c.want, got)
			}
		})
	}
}

// registeredMetrics are the metric names serve registers (cmd/vramgate),
// with the series names of its histograms.
func registeredMetrics(t *testing.T) map[string]bool {
	t.Helper()
	src, err := os.ReadFile("../../cmd/vramgate/metrics.go")
	if err != nil {
		t.Fatal(err)
	}
	names := map[string]bool{}
	for _, m := range regexp.MustCompile(`reg\.(Counter|Histogram|GaugeFunc)\("(vramgate_[a-z_]+)"|gauge\("(vramgate_[a-z_]+)"`).FindAllStringSubmatch(string(src), -1) {
		name := m[2] + m[3]
		names[name] = true
		if m[1] == "Histogram" {
			for _, suffix := range []string{"_bucket", "_sum", "_count"} {
				names[name+suffix] = true
			}
		}
	}
	if len(names) < 15 {
		t.Fatalf("found only %d metric names in cmd/vramgate/metrics.go: %v", len(names), slices.Sorted(maps.Keys(names)))
	}
	return names
}

var metricRef = regexp.MustCompile(`\bvramgate_[a-z_]+`)

// TestObservabilityMetricNames: the alert rules and the dashboard use only
// metrics the orchestrator serves, and the rules cover design §9's alerts.
func TestObservabilityMetricNames(t *testing.T) {
	known := registeredMetrics(t)
	for _, file := range []string{"prometheus/rules.yml", "grafana/dashboards/vramgate.json"} {
		data, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		refs := metricRef.FindAllString(string(data), -1)
		if len(refs) == 0 {
			t.Errorf("%s uses no vramgate metric", file)
		}
		for _, name := range refs {
			if !known[name] {
				t.Errorf("%s uses %s, which serve does not register", file, name)
			}
		}
	}
	var rules struct {
		Groups []struct {
			Rules []struct {
				Alert       string            `yaml:"alert"`
				Expr        string            `yaml:"expr"`
				Annotations map[string]string `yaml:"annotations"`
			} `yaml:"rules"`
		} `yaml:"groups"`
	}
	data, err := os.ReadFile("prometheus/rules.yml")
	if err != nil {
		t.Fatal(err)
	}
	if err := yaml.Unmarshal(data, &rules); err != nil {
		t.Fatal(err)
	}
	exprs := map[string]string{}
	const runbooks = "https://github.com/Cl3mi/vramgate/blob/main/docs/runbooks/"
	for _, g := range rules.Groups {
		for _, r := range g.Rules {
			exprs[r.Alert] = r.Expr
			// Every alert links its runbook, a file of docs/runbooks.
			file, _, _ := strings.Cut(strings.TrimPrefix(r.Annotations["runbook_url"], runbooks), "#")
			if !strings.HasPrefix(r.Annotations["runbook_url"], runbooks) || !strings.HasSuffix(file, ".md") {
				t.Errorf("alert %s: runbook_url %q is not a runbook of %s", r.Alert, r.Annotations["runbook_url"], runbooks)
			} else if _, err := os.Stat(filepath.Join("../../docs/runbooks", file)); err != nil {
				t.Errorf("alert %s: runbook_url %q: %v", r.Alert, r.Annotations["runbook_url"], err)
			}
		}
	}
	// Design §9 / M6 decision 5: one alert per condition, on these series.
	// The certificate alerts compare with the thresholds of health. The
	// last three watch alerting itself.
	for alert, uses := range map[string][]string{
		"VramgateCertificateExpiring":    {`vramgate_cert_expiry_seconds{service!="intermediate-ca"}`, `< vramgate_cert_warning_seconds{service!="intermediate-ca"}`},
		"VramgateIntermediateCAExpiring": {`vramgate_cert_expiry_seconds{service="intermediate-ca"}`, `< vramgate_cert_warning_seconds{service="intermediate-ca"}`},
		"VramgateModelFailed":            {`vramgate_model_state{state="failed"}`},
		"VramgateVRAMPressure":           {`vramgate_vram_bytes{kind="reserved",model=""}`, `vramgate_queue_depth`},
		"VramgateRuntimeRestartLoop":     {"increase(vramgate_runtime_restarts_total[1h]) >= 2"},
		"VramgateDown":                   {`up{job="vramgate"}`},
		"VramgateNotReady":               {`vramgate_health_status{status="failing"}`},
		"VramgateWatchdog":               {"vector(1)"},
		"VramgateAlertmanagerDown":       {`up{job="alertmanager"}`},
		"VramgateNotificationsFailing":   {"increase(alertmanager_notifications_failed_total[15m]) > 0"},
	} {
		for _, u := range uses {
			if !strings.Contains(exprs[alert], u) {
				t.Errorf("alert %s: expr %q does not use %s", alert, exprs[alert], u)
			}
		}
	}
	if len(exprs) != 10 {
		t.Errorf("rules.yml has the alerts %v, want the 10 above", slices.Sorted(maps.Keys(exprs)))
	}
}

// TestGrafanaTempoDatasource: the stack's Tempo, queried over the tracing
// network, not the default.
func TestGrafanaTempoDatasource(t *testing.T) {
	data, err := os.ReadFile("grafana/provisioning/datasources/tempo.yml")
	if err != nil {
		t.Fatal(err)
	}
	var ds struct {
		Datasources []struct {
			UID, Type, Access, URL string
			IsDefault              bool `yaml:"isDefault"`
			Editable               bool `yaml:"editable"`
		} `yaml:"datasources"`
	}
	if err := yaml.Unmarshal(data, &ds); err != nil {
		t.Fatal(err)
	}
	if len(ds.Datasources) != 1 {
		t.Fatalf("%d datasources, want 1", len(ds.Datasources))
	}
	if d := ds.Datasources[0]; d.UID != "tempo" || d.Type != "tempo" || d.Access != "proxy" || d.URL != "http://tempo:3200" || d.IsDefault || d.Editable {
		t.Errorf("datasource %+v, want uid and type tempo, access proxy, url http://tempo:3200, not default, not editable", d)
	}
}

// TestGrafanaProvisioning: the Prometheus datasource, the default; the
// dashboard queries only it and covers the areas of design §9.
func TestGrafanaProvisioning(t *testing.T) {
	data, err := os.ReadFile("grafana/provisioning/datasources/prometheus.yml")
	if err != nil {
		t.Fatal(err)
	}
	var ds struct {
		Datasources []struct {
			UID, Type, Access, URL string
			IsDefault              bool `yaml:"isDefault"`
		} `yaml:"datasources"`
	}
	if err := yaml.Unmarshal(data, &ds); err != nil {
		t.Fatal(err)
	}
	if len(ds.Datasources) != 1 {
		t.Fatalf("%d datasources, want 1", len(ds.Datasources))
	}
	if d := ds.Datasources[0]; d.UID != "prometheus" || d.Type != "prometheus" || d.Access != "proxy" || d.URL != "http://prometheus:9090" || !d.IsDefault {
		t.Errorf("datasource %+v, want uid and type prometheus, access proxy, url http://prometheus:9090, default", d)
	}

	data, err = os.ReadFile("grafana/provisioning/dashboards/vramgate.yml")
	if err != nil {
		t.Fatal(err)
	}
	var prov struct {
		Providers []struct {
			Type           string `yaml:"type"`
			AllowUIUpdates bool   `yaml:"allowUiUpdates"`
			Options        struct {
				Path string `yaml:"path"`
			} `yaml:"options"`
		} `yaml:"providers"`
	}
	if err := yaml.Unmarshal(data, &prov); err != nil {
		t.Fatal(err)
	}
	// The path where compose.yaml mounts grafana/dashboards.
	if len(prov.Providers) != 1 || prov.Providers[0].Type != "file" || prov.Providers[0].Options.Path != "/etc/grafana/dashboards" || prov.Providers[0].AllowUIUpdates {
		t.Errorf("dashboard providers %+v, want one file provider of /etc/grafana/dashboards without UI updates", prov.Providers)
	}

	data, err = os.ReadFile("grafana/dashboards/vramgate.json")
	if err != nil {
		t.Fatal(err)
	}
	type datasource struct{ Type, UID string }
	var dash struct {
		UID    string `json:"uid"`
		Title  string `json:"title"`
		Panels []struct {
			ID         int         `json:"id"`
			Type       string      `json:"type"`
			Title      string      `json:"title"`
			Datasource *datasource `json:"datasource"`
			Targets    []struct {
				Datasource *datasource `json:"datasource"`
				Expr       string      `json:"expr"`
			} `json:"targets"`
		} `json:"panels"`
	}
	if err := json.Unmarshal(data, &dash); err != nil {
		t.Fatal(err)
	}
	if dash.UID != "vramgate" || dash.Title != "vramgate" {
		t.Errorf("dashboard uid %q title %q, want vramgate", dash.UID, dash.Title)
	}
	ids := map[int]bool{}
	var titles []string
	prom := datasource{Type: "prometheus", UID: "prometheus"}
	for _, p := range dash.Panels {
		if ids[p.ID] {
			t.Errorf("panel id %d twice", p.ID)
		}
		ids[p.ID] = true
		titles = append(titles, strings.ToLower(p.Title))
		if p.Type == "row" {
			continue
		}
		if p.Datasource == nil || *p.Datasource != prom || len(p.Targets) == 0 {
			t.Errorf("panel %q: datasource %v, %d targets; want the provisioned Prometheus and a query", p.Title, p.Datasource, len(p.Targets))
		}
		for _, tg := range p.Targets {
			if tg.Datasource == nil || *tg.Datasource != prom || strings.TrimSpace(tg.Expr) == "" {
				t.Errorf("panel %q: target datasource %v expr %q", p.Title, tg.Datasource, tg.Expr)
			}
		}
	}
	all := strings.Join(titles, " | ")
	for _, area := range []string{"health", "gpu", "vram", "model", "queue", "duration", "first token", "certificate", "restarts"} {
		if !strings.Contains(all, area) {
			t.Errorf("no panel or row title mentions %q: %s", area, all)
		}
	}
}
