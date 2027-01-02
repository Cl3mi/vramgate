package main

import (
	"bytes"
	"context"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/bench"
)

func TestBenchFlags(t *testing.T) {
	for _, tc := range []struct {
		name string
		args []string
		want string
	}{
		{"no runs", []string{"--runs", "0"}, "--runs"},
		{"no cold runs", []string{"--cold-runs", "0"}, "--cold-runs"},
		{"disruptive without a terminal", []string{"--disruptive"}, "needs --yes"},
		{"stray argument", []string{"chat"}, "unexpected argument"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := cmdBench(context.Background(), tc.args, strings.NewReader(""), io.Discard, io.Discard)
			if exitCode(err) != 2 || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("err %v (exit %d), want exit 2 naming %q", err, exitCode(err), tc.want)
			}
		})
	}

	file := filepath.Join(t.TempDir(), "key")
	if err := os.WriteFile(file, []byte("sk-from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	env := func(string) string { return "sk-from-env" }
	if k, err := benchKey(file, env); err != nil || k != "sk-from-file" {
		t.Errorf("benchKey(file) = %q, %v", k, err)
	}
	if k, err := benchKey("", env); err != nil || k != "sk-from-env" {
		t.Errorf("benchKey(env) = %q, %v", k, err)
	}
	if k, err := benchKey("", func(string) string { return "" }); err != nil || k != "" {
		t.Errorf("no key: %q, %v; want none (serve's plain listener)", k, err)
	}
	if _, err := benchKey(filepath.Join(t.TempDir(), "missing"), env); err == nil {
		t.Error("a missing key file: want an error")
	}
}

func TestBenchGatewayPath(t *testing.T) {
	for url, want := range map[string]string{
		"http://127.0.0.1:8090":       "direct",
		"https://127.0.0.1:8443":      "edge",
		"https://gateway.example.lan": "edge",
	} {
		if got := gatewayPath(url); got != want {
			t.Errorf("gatewayPath(%s) = %s, want %s", url, got, want)
		}
	}
}

func TestBenchConfirmation(t *testing.T) {
	old := isTerminal
	isTerminal = func(io.Reader) bool { return true }
	t.Cleanup(func() { isTerminal = old })
	var errOut bytes.Buffer
	args := []string{"--disruptive", "--catalog", "../../catalog/dev.yaml", "--admin-socket", filepath.Join(t.TempDir(), "none.sock")}
	err := cmdBench(context.Background(), args, strings.NewReader("no\n"), io.Discard, &errOut)
	if exitCode(err) != 2 || strings.Contains(err.Error(), "admin socket") {
		t.Errorf("err %v (exit %d), want exit 2 before any admin call", err, exitCode(err))
	}
	for _, want := range []string{"qwen2.5-1.5b-instruct", "swaps alias chat", "Continue? [y/N]"} {
		if !strings.Contains(errOut.String(), want) {
			t.Errorf("confirmation lacks %q:\n%s", want, errOut.String())
		}
	}
	if strings.Contains(errOut.String(), "swaps alias embed") {
		t.Errorf("the confirmation offers to swap the locked alias embed:\n%s", errOut.String())
	}
}

func TestBenchReportUpdate(t *testing.T) {
	dir := t.TempDir()
	data, err := os.ReadFile("../../internal/bench/testdata/report.json")
	if err != nil {
		t.Fatal(err)
	}
	report := filepath.Join(dir, "report.json")
	if err := os.WriteFile(report, data, 0o600); err != nil {
		t.Fatal(err)
	}
	doc := filepath.Join(dir, "README.md")
	if err := os.WriteFile(doc, []byte("# x\n\n<!-- bench:summary:begin -->\nold\n<!-- bench:summary:end -->\n\nprose\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmdBenchReport([]string{"--update", doc, report}, io.Discard); err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(doc)
	r := loadBenchReport(t, report)
	want, _ := r.Section("summary")
	if !strings.Contains(string(got), "<!-- bench:summary:begin -->\n"+want+"<!-- bench:summary:end -->\n\nprose\n") || strings.Contains(string(got), "\nold\n") {
		t.Errorf("updated doc:\n%s", got)
	}

	plain := filepath.Join(dir, "plain.md")
	if err := os.WriteFile(plain, []byte("no markers\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := cmdBenchReport([]string{"--update", plain, report}, io.Discard); err == nil || !strings.Contains(err.Error(), "plain.md") {
		t.Errorf("a file without markers: err %v, want one naming it", err)
	}

	var out bytes.Buffer
	if err := cmdBenchReport([]string{report}, &out); err != nil || out.String() != r.Markdown() {
		t.Errorf("bench report REPORT: %v, output differs from the report's Markdown", err)
	}
}

func loadBenchReport(t *testing.T, path string) bench.Report {
	t.Helper()
	r, err := readBenchReport(path)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestBenchModelsList(t *testing.T) {
	if got := modelList(" chat, embed ,,qwen "); !slices.Equal(got, []string{"chat", "embed", "qwen"}) {
		t.Errorf("modelList = %q", got)
	}
	if got := modelList(""); got != nil {
		t.Errorf("modelList(\"\") = %q, want nil (every alias target)", got)
	}
}
