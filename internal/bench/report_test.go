package bench

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite testdata/report.golden.md")

func loadReport(t *testing.T) Report {
	t.Helper()
	data, err := os.ReadFile("testdata/report.json")
	if err != nil {
		t.Fatal(err)
	}
	var r Report
	if err := json.Unmarshal(data, &r); err != nil {
		t.Fatal(err)
	}
	return r
}

func TestMarkdownGolden(t *testing.T) {
	got := loadReport(t).Markdown()
	const golden = "testdata/report.golden.md"
	if *update {
		if err := os.WriteFile(golden, []byte(got), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(golden)
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Errorf("Markdown differs from %s (run with -update and check the diff):\n%s", golden, got)
	}
}

func TestSection(t *testing.T) {
	r := loadReport(t)
	sum, err := r.Section("summary")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"| Measurement | Result |", "≈ 0.14 ms", "Cold load to first token, qwen2.5-1.5b-instruct-q4 | **50.4 s**", "41.2 ms", "63.4 tok/s", "8 ms", "**0**"} {
		if !strings.Contains(sum, want) {
			t.Errorf("summary lacks %q:\n%s", want, sum)
		}
	}
	models, err := r.Section("models")
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{"qwen2.5-1.5b-instruct-q4", "bge-small-en-v1.5", "2048 MiB", "1198 MiB", "8.12 ms"} {
		if !strings.Contains(models, want) {
			t.Errorf("models lacks %q:\n%s", want, models)
		}
	}
	if _, err := r.Section("nope"); err == nil {
		t.Error(`Section("nope"): want an error`)
	}
}

func TestReportJSONRoundTrip(t *testing.T) {
	r := loadReport(t)
	data, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{`"version":1`, `"started":`, `"command":`, `"host":{"gpu":`, `"compute":"7.5"`, `"memory_mib":6144`,
		`"gateway":{"url":`, `"path":"direct"`, `"catalog":{"file":`, `"sha256":`, `"models":[{"id":`, `"revision":`,
		`"results":[{"name":"ttft","model":`, `"unit":"ms","runs":10,"p50":41.2,"p95":48.9,"min":39.5,"max":48.9`, `"skipped":[{"name":"standby"`, `"reason":`} {
		if !bytes.Contains(data, []byte(key)) {
			t.Errorf("JSON lacks %s:\n%s", key, data)
		}
	}
	var back Report
	if err := json.Unmarshal(data, &back); err != nil {
		t.Fatal(err)
	}
	if back.Markdown() != r.Markdown() {
		t.Error("the report changed in a JSON round trip")
	}
}
