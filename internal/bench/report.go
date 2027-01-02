package bench

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Report is what one bench run measured, and on what.
type Report struct {
	Version int               `json:"version"`
	Started time.Time         `json:"started"`
	Command string            `json:"command"`
	Host    Host              `json:"host"`
	Gateway Gateway           `json:"gateway"`
	Catalog CatalogInfo       `json:"catalog"`
	Aliases map[string]string `json:"aliases,omitempty"`
	Results []Result          `json:"results"`
	Skipped []Skip            `json:"skipped"`
	// Error is why the run ended early; the results are those measured
	// until then.
	Error string `json:"error,omitempty"`
}

// Host is the machine the bench ran on. Local is false when the bench ran
// elsewhere than the gateway, and the other fields are then empty.
type Host struct {
	GPU       string `json:"gpu"`
	Compute   string `json:"compute"`
	MemoryMiB int    `json:"memory_mib"`
	Driver    string `json:"driver"`
	CPU       string `json:"cpu"`
	Local     bool   `json:"local"`
}

// Gateway is the API the bench measured. Path is "direct" for serve's own
// listener and "edge" for anything in front of it (Caddy and LiteLLM).
type Gateway struct {
	URL     string `json:"url"`
	Path    string `json:"path"`
	Version string `json:"version"`
}

// CatalogInfo identifies the catalog the gateway served.
type CatalogInfo struct {
	File   string      `json:"file"`
	SHA256 string      `json:"sha256"`
	Models []ModelInfo `json:"models"`
}

// ModelInfo is one catalog entry, with its estimated and learned VRAM.
type ModelInfo struct {
	ID          string `json:"id"`
	Runtime     string `json:"runtime"`
	Image       string `json:"image"`
	Revision    string `json:"revision"`
	EstimateMiB int    `json:"estimate_mib"`
	LearnedMiB  int    `json:"learned_mib"`
}

// Result is one figure for one model (or alias) over its runs.
type Result struct {
	Name  string `json:"name"`
	Model string `json:"model"`
	Unit  string `json:"unit"`
	Summary
	Note string `json:"note,omitempty"`
}

// Skip is a measurement that did not run, and why.
type Skip struct {
	Name   string `json:"name"`
	Model  string `json:"model"`
	Reason string `json:"reason"`
}

// labels names each figure in the Markdown.
var labels = map[string]string{
	"ttft":                 "Time to first token",
	"decode":               "Decode",
	"total":                "Total time",
	"latency":              "Latency",
	"rtf":                  "Real-time factor",
	"per_page":             "Per page",
	"cold_ttfb":            "Cold load to first byte",
	"standby":              "Standby",
	"wake_ttfb":            "Wake to first byte",
	"swap":                 "Alias swap",
	"swap_failed_requests": "Failed requests during a swap",
	"overhead_direct":      "Straight to the runtime",
	"overhead_gateway":     "Through the gateway",
}

// groups are the Markdown's result tables, in order.
var groups = []struct {
	title string
	names []string
}{
	{"Loaded models", []string{"ttft", "decode", "total", "latency", "rtf", "per_page"}},
	{"Cold loads and sleep", []string{"cold_ttfb", "standby", "wake_ttfb"}},
	{"Alias swaps", []string{"swap", "swap_failed_requests"}},
	{"Gateway overhead (in-process)", []string{"overhead_direct", "overhead_gateway"}},
}

// Markdown renders the whole report.
func (r Report) Markdown() string {
	var b strings.Builder
	fmt.Fprintf(&b, "# vramgate bench, %s\n\n", r.Started.UTC().Format("2006-01-02 15:04 UTC"))
	b.WriteString("| | |\n|---|---|\n")
	fmt.Fprintf(&b, "| Host | %s |\n", r.Host.describe())
	gw := fmt.Sprintf("%s (%s)", r.Gateway.URL, r.Gateway.Path)
	if r.Gateway.Version != "" {
		gw += ", vramgate " + r.Gateway.Version
	}
	fmt.Fprintf(&b, "| Gateway | %s |\n", gw)
	if r.Catalog.File != "" {
		fmt.Fprintf(&b, "| Catalog | %s, sha256 %s |\n", r.Catalog.File, short(r.Catalog.SHA256))
	}
	fmt.Fprintf(&b, "| Command | `%s` |\n", r.Command)
	if r.Error != "" {
		fmt.Fprintf(&b, "| Ended early | %s |\n", strings.ReplaceAll(r.Error, "\n", "; "))
	}
	if len(r.Catalog.Models) > 0 {
		b.WriteString("\n## Models\n\n")
		b.WriteString(r.models())
	}
	for _, g := range groups {
		var rows []Result
		for _, res := range r.Results {
			if slices.Contains(g.names, res.Name) {
				rows = append(rows, res)
			}
		}
		if len(rows) == 0 {
			continue
		}
		fmt.Fprintf(&b, "\n## %s\n\n", g.title)
		b.WriteString("| Measurement | Model | Runs | p50 | p95 | Min | Max | Note |\n|---|---|---:|---:|---:|---:|---:|---|\n")
		for _, res := range rows {
			fmt.Fprintf(&b, "| %s | %s | %d | %s | %s | %s | %s | %s |\n", label(res.Name), res.Model, res.Runs,
				value(res.P50, res.Unit), value(res.P95, res.Unit), value(res.Min, res.Unit), value(res.Max, res.Unit), res.Note)
		}
	}
	if len(r.Skipped) > 0 {
		b.WriteString("\n## Skipped\n\n")
		for _, s := range r.Skipped {
			what := label(s.Name)
			if s.Model != "" {
				what += ", " + s.Model
			}
			fmt.Fprintf(&b, "- %s: %s\n", what, s.Reason)
		}
	}
	return b.String()
}

// Section renders one generated doc section: "summary" (the README's
// table) or "models" (the reference's per-model table).
func (r Report) Section(name string) (string, error) {
	switch name {
	case "summary":
		return r.summary(), nil
	case "models":
		return r.models(), nil
	}
	return "", fmt.Errorf("no bench section %q (summary, models)", name)
}

func (r Report) summary() string {
	var b strings.Builder
	b.WriteString("| Measurement | Result |\n|---|---:|\n")
	row := func(what, result string) { fmt.Fprintf(&b, "| %s | %s |\n", what, result) }
	if d, ok := r.find("overhead_direct", ""); ok {
		if g, ok := r.find("overhead_gateway", ""); ok {
			row("Gateway overhead per request (in-process)", fmt.Sprintf("**≈ %.2f ms** (%s vs. %s direct)",
				(g.P50-d.P50)/1000, value(g.P50, g.Unit), value(d.P50, d.Unit)))
		}
	}
	chat := r.Aliases["chat"]
	if res, ok := r.find("cold_ttfb", chat); ok {
		row("Cold load to first token, "+chat, bold(res))
	}
	if res, ok := r.find("ttft", chat); ok {
		row("Time to first token, loaded", bold(res))
	}
	if res, ok := r.find("decode", chat); ok {
		row("Decode speed", bold(res))
	}
	if res, ok := r.find("swap", "chat"); ok {
		row("Alias flip to a resident model", bold(res))
	}
	if res, ok := r.find("swap_failed_requests", "chat"); ok {
		row("Requests dropped during a swap, 8 concurrent streams", bold(res))
	}
	return b.String()
}

func (r Report) models() string {
	var b strings.Builder
	b.WriteString("| Model | Runtime | VRAM estimate | Learned | Loaded | Decode | Cold load |\n|---|---|---:|---:|---:|---:|---:|\n")
	for _, m := range r.Catalog.Models {
		loaded, decode, cold := "–", "–", "–"
		if res, ok := r.find("ttft", m.ID); ok {
			loaded = value(res.P50, res.Unit) + " to first token"
		} else if res, ok := r.find("latency", m.ID); ok {
			loaded = value(res.P50, res.Unit)
		}
		if res, ok := r.find("decode", m.ID); ok {
			decode = value(res.P50, res.Unit)
		}
		if res, ok := r.find("cold_ttfb", m.ID); ok {
			cold = value(res.P50, res.Unit)
		}
		learned := "–"
		if m.LearnedMiB > 0 {
			learned = strconv.Itoa(m.LearnedMiB) + " MiB"
		}
		fmt.Fprintf(&b, "| %s | %s | %d MiB | %s | %s | %s | %s |\n", m.ID, m.Runtime, m.EstimateMiB, learned, loaded, decode, cold)
	}
	return b.String()
}

func (r Report) find(name, model string) (Result, bool) {
	for _, res := range r.Results {
		if res.Name == name && res.Model == model {
			return res, true
		}
	}
	return Result{}, false
}

func (h Host) describe() string {
	if !h.Local {
		return "not local (the bench ran on another machine than the gateway)"
	}
	var parts []string
	if h.GPU != "" {
		parts = append(parts, fmt.Sprintf("%s, %d MiB, compute %s, driver %s", h.GPU, h.MemoryMiB, h.Compute, h.Driver))
	}
	if h.CPU != "" {
		parts = append(parts, h.CPU)
	}
	if len(parts) == 0 {
		return "unknown"
	}
	return strings.Join(parts, "; ")
}

func label(name string) string {
	if l, ok := labels[name]; ok {
		return l
	}
	return name
}

func short(sha string) string {
	if len(sha) > 12 {
		return sha[:12]
	}
	return sha
}

func bold(res Result) string { return "**" + value(res.P50, res.Unit) + "**" }

// value prints x with at most 3 significant digits (whole numbers from 100
// on) and its unit.
func value(x float64, unit string) string {
	var s string
	switch {
	case x >= 100 || x <= -100:
		s = strconv.FormatFloat(x, 'f', 0, 64)
	default:
		s = strconv.FormatFloat(x, 'g', 3, 64)
	}
	if unit == "" {
		return s
	}
	return s + " " + unit
}
