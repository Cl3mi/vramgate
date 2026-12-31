package catalog

import (
	"strings"
	"testing"
)

// findings checks that got has exactly the levels want, in order, and
// that each message contains the matching substring.
func findings(t *testing.T, got []Finding, rule string, want ...[2]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Fatalf("got %d findings %+v, want %d", len(got), got, len(want))
	}
	for i, f := range got {
		if f.Rule != rule {
			t.Errorf("finding %d: rule %q, want %q", i, f.Rule, rule)
		}
		if string(f.Level) != want[i][0] || !strings.Contains(f.Message, want[i][1]) {
			t.Errorf("finding %d: %s %q, want %s containing %q", i, f.Level, f.Message, want[i][0], want[i][1])
		}
		if f.Level != LevelOK && f.Fix == "" {
			t.Errorf("finding %d: %s without a fix", i, f.Level)
		}
	}
}

func model(id string, mib int, mutate ...func(*Model)) Model {
	m := validModel()
	m.ID, m.VRAMEstimateMiB, m.Compute = id, mib, "7.5+"
	for _, f := range mutate {
		f(&m)
	}
	return m
}

func TestCheckCompute(t *testing.T) {
	blackwell := ComputeCap{12, 0}
	turing := func(m *Model) { m.Compute = "7.5" }
	for _, tc := range []struct {
		name   string
		models []Model
		want   [][2]string
	}{
		{"all match", []Model{model("a", 1), model("b", 1, func(m *Model) { m.Compute = "7.5-12.0" })},
			[][2]string{{"ok", "2 models run on compute 12.0"}}},
		{"turing build", []Model{model("a", 1), model("tei", 1, turing)},
			[][2]string{{"fail", "tei: its image runs on compute 7.5, the GPU has 12.0"}}},
		{"no range", []Model{model("a", 1, func(m *Model) { m.Compute = "" })},
			[][2]string{{"warn", "a: no compute"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings(t, CheckCompute(&Catalog{Models: tc.models}, blackwell), "compute", tc.want...)
		})
	}
}

func TestCheckFit(t *testing.T) {
	for _, tc := range []struct {
		name    string
		models  []Model
		aliases map[string]string
		in      FitInput
		want    [][2]string
	}{
		{"fits", []Model{model("a", 2048), model("b", 1024)}, map[string]string{"chat": "a", "embed": "b"},
			FitInput{BudgetMiB: 5632}, [][2]string{{"ok", "aliases: 2 models, 3072 of 5632 MiB: resident"}}},
		{"aliases swap", []Model{model("a", 4096), model("b", 2048)}, map[string]string{"chat": "a", "ocr": "b"},
			FitInput{BudgetMiB: 5632}, [][2]string{{"ok", "6144 of 5632 MiB: swap"}}},
		{"too large", []Model{model("big", 6000)}, nil,
			FitInput{BudgetMiB: 5632}, [][2]string{{"fail", "big needs 6000 MiB, the budget is 5632 MiB"}, {"ok", "aliases: 0 models"}}},
		{"pinned and largest on-demand", []Model{model("p1", 3000), model("p2", 2000), model("od", 1024), model("small", 10)}, nil,
			FitInput{BudgetMiB: 5632, Pinned: map[string]bool{"p1": true, "p2": true}},
			[][2]string{{"fail", "pinned p1, p2 (5000 MiB) and the largest on-demand model od (1024 MiB) need 6024 MiB"}, {"ok", "aliases"}}},
		{"pinned only", []Model{model("p1", 3000), model("p2", 3000)}, nil,
			FitInput{BudgetMiB: 5632, Pinned: map[string]bool{"p1": true, "p2": true}},
			[][2]string{{"fail", "pinned p1, p2 (6000 MiB) need 6000 MiB"}, {"ok", "aliases"}}},
		{"learned wins", []Model{model("a", 1024)}, nil,
			FitInput{BudgetMiB: 5632, LearnedMiB: map[string]int{"a": 6000}}, [][2]string{{"fail", "a needs 6000 MiB"}, {"ok", "aliases"}}},
		{"disabled ignored", []Model{model("a", 1024), model("off", 9000)}, map[string]string{"x": "off"},
			FitInput{BudgetMiB: 5632, Disabled: map[string]bool{"off": true}}, [][2]string{{"ok", "aliases: 0 models"}}},
		{"stale state", []Model{model("a", 1024)}, nil,
			FitInput{BudgetMiB: 5632, Pinned: map[string]bool{"gone": true}, LearnedMiB: map[string]int{"gone": 99999}},
			[][2]string{{"ok", "aliases"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &Catalog{Models: tc.models, Aliases: tc.aliases}
			findings(t, CheckFit(c, tc.in), "fit", tc.want...)
		})
	}
}

func TestCheckPickle(t *testing.T) {
	inc := func(allow bool, files ...string) func(*Model) {
		return func(m *Model) { m.AllowPickle, m.Source.Include = allow, files }
	}
	for _, tc := range []struct {
		name string
		m    Model
		want [][2]string
	}{
		{"pytorch bin", model("a", 1, inc(false, "config.json", "pytorch_model.bin")), [][2]string{{"fail", "a: source.include pytorch_model.bin"}}},
		{"wildcard bin", model("a", 1, inc(false, "*.bin")), [][2]string{{"fail", "*.bin"}}},
		{"sharded bin", model("a", 1, inc(false, "pytorch_model-*.bin")), [][2]string{{"fail", "pytorch_model-*.bin"}}},
		{"ckpt in a directory", model("a", 1, inc(false, "weights/x.ckpt")), [][2]string{{"fail", "weights/x.ckpt"}}},
		{"ctranslate2 model.bin", model("a", 1, inc(false, "model.bin", "config.json")), [][2]string{{"ok", "no pickle"}}},
		{"allowed", model("a", 1, inc(true, "pytorch_model.bin")), [][2]string{{"ok", "no pickle"}}},
		{"allowed but not needed", model("a", 1, inc(true, "model.safetensors")), [][2]string{{"warn", "a: allow_pickle is set"}}},
		{"in image", model("d", 1, func(m *Model) { m.Runtime, m.Source = "docling", Source{} }), [][2]string{{"ok", "no pickle"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			findings(t, CheckPickle(&Catalog{Models: []Model{tc.m}}), "pickle", tc.want...)
		})
	}
}
