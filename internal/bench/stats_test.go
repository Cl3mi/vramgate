package bench

import (
	"os"
	"strings"
	"testing"
)

func TestSummarize(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []float64
		want Summary
	}{
		{"one sample", []float64{5}, Summary{Runs: 1, P50: 5, P95: 5, Min: 5, Max: 5}},
		{"ten", []float64{1, 2, 3, 4, 5, 6, 7, 8, 9, 10}, Summary{Runs: 10, P50: 5, P95: 10, Min: 1, Max: 10}},
		{"unsorted", []float64{10, 3, 1, 8, 5, 2, 9, 4, 7, 6}, Summary{Runs: 10, P50: 5, P95: 10, Min: 1, Max: 10}},
		{"empty", nil, Summary{}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]float64(nil), tc.in...)
			if got := Summarize(in); got != tc.want {
				t.Errorf("Summarize(%v) = %+v, want %+v", tc.in, got, tc.want)
			}
			for i := range in {
				if in[i] != tc.in[i] {
					t.Fatalf("Summarize changed its input: %v", in)
				}
			}
		})
	}
}

func TestParseOverhead(t *testing.T) {
	f, err := os.Open("testdata/overhead.txt")
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	got, err := ParseOverhead(f)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("got %d results, want 2: %+v", len(got), got)
	}
	for i, want := range []struct {
		name string
		p50  float64
	}{{"overhead_direct", 74}, {"overhead_gateway", 214}} {
		r := got[i]
		if r.Name != want.name || r.Unit != "µs" || r.Note != "in-process" || r.Runs != 6 || r.P50 != want.p50 {
			t.Errorf("result %d = %+v, want %s, p50 %v µs, 6 runs, in-process", i, r, want.name, want.p50)
		}
	}

	if _, err := ParseOverhead(strings.NewReader("PASS\nok  \tgithub.com/Cl3mi/vramgate/test/integration\t1.2s\n")); err == nil {
		t.Error("output without benchmark lines: want an error")
	}
}
