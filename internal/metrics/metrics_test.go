package metrics

import (
	"bufio"
	"math"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"testing"
)

func text(t *testing.T, r *Registry) string {
	t.Helper()
	var b strings.Builder
	if _, err := r.WriteTo(&b); err != nil {
		t.Fatal(err)
	}
	return b.String()
}

func TestExposition(t *testing.T) {
	r := NewRegistry()
	req := r.Counter("vramgate_requests_total", "Requests served.", "model", "code")
	req.Inc("b", "200")
	req.Add(2, "a", "200")
	req.Inc("a", "503")
	req.Add(-1, "a", "200") // counters only go up
	lat := r.Histogram("vramgate_request_duration_seconds", "Request latency.", []float64{0.5, 1, 2.5}, "model")
	for _, v := range []float64{0.25, 0.5, 0.75, 3, 100} {
		lat.Observe(v, "a")
	}
	r.GaugeFunc("vramgate_vram_bytes", "VRAM.", []string{"kind"}, func(set func(float64, ...string)) {
		set(2048, "reserved")
		set(6144, "budget")
	})
	r.GaugeFunc("vramgate_empty", "Never set.", nil, func(func(float64, ...string)) {})
	r.Counter("vramgate_unused_total", "No series yet.", "model")
	want := `# HELP vramgate_request_duration_seconds Request latency.
# TYPE vramgate_request_duration_seconds histogram
vramgate_request_duration_seconds_bucket{model="a",le="0.5"} 2
vramgate_request_duration_seconds_bucket{model="a",le="1"} 3
vramgate_request_duration_seconds_bucket{model="a",le="2.5"} 3
vramgate_request_duration_seconds_bucket{model="a",le="+Inf"} 5
vramgate_request_duration_seconds_sum{model="a"} 104.5
vramgate_request_duration_seconds_count{model="a"} 5
# HELP vramgate_requests_total Requests served.
# TYPE vramgate_requests_total counter
vramgate_requests_total{model="a",code="200"} 2
vramgate_requests_total{model="a",code="503"} 1
vramgate_requests_total{model="b",code="200"} 1
# HELP vramgate_vram_bytes VRAM.
# TYPE vramgate_vram_bytes gauge
vramgate_vram_bytes{kind="budget"} 6144
vramgate_vram_bytes{kind="reserved"} 2048
`
	got := text(t, r)
	if got != want {
		t.Fatalf("exposition:\n%s\nwant:\n%s", got, want)
	}
	if again := text(t, r); again != got {
		t.Fatalf("second scrape differs:\n%s", again)
	}
	checkFormat(t, got)
}

func TestEscaping(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("x_total", "Help with a \\ backslash\nand a newline; \"quotes\" stay.", "v")
	c.Inc("back\\slash \"quoted\"\nnext line")
	r.GaugeFunc("unlabelled", "", nil, func(set func(float64, ...string)) { set(1) })
	// An empty help text keeps the space after the name, as client_golang
	// writes it.
	want := "# HELP unlabelled \n" + `# TYPE unlabelled gauge
unlabelled 1
# HELP x_total Help with a \\ backslash\nand a newline; "quotes" stay.
# TYPE x_total counter
x_total{v="back\\slash \"quoted\"\nnext line"} 1
`
	if got := text(t, r); got != want {
		t.Fatalf("escaping:\n%s\nwant:\n%s", got, want)
	}
}

func TestValues(t *testing.T) {
	r := NewRegistry()
	r.GaugeFunc("g", "h", []string{"v"}, func(set func(float64, ...string)) {
		set(math.Inf(1), "inf")
		set(math.Inf(-1), "minus-inf")
		set(math.NaN(), "nan")
		set(-1.5, "negative")
		set(1e21, "big")
		set(6442450944, "bytes")
		set(0.42, "ratio")
		set(42, "dup")
		set(43, "dup") // the last value of a label set wins
	})
	got := text(t, r)
	for _, line := range []string{
		`g{v="big"} 1e+21`, `g{v="bytes"} 6442450944`, `g{v="ratio"} 0.42`, `g{v="dup"} 43`, `g{v="inf"} +Inf`, `g{v="minus-inf"} -Inf`, `g{v="nan"} NaN`, `g{v="negative"} -1.5`,
	} {
		if !strings.Contains(got, line+"\n") {
			t.Errorf("missing %q in\n%s", line, got)
		}
	}
	if strings.Count(got, `v="dup"`) != 1 {
		t.Errorf("duplicate label set written twice:\n%s", got)
	}
	checkFormat(t, got)
}

func TestHistogramBucketsAreCumulative(t *testing.T) {
	r := NewRegistry()
	h := r.Histogram("h_seconds", "h", []float64{1, 2, 4})
	for _, v := range []float64{0, 1, 1.5, 2, 3, 4, 5} {
		h.Observe(v)
	}
	// Not measurements: they would make the sum, and every rate of it,
	// infinite or NaN for good.
	for _, v := range []float64{math.NaN(), math.Inf(1), math.Inf(-1)} {
		h.Observe(v)
	}
	got := text(t, r)
	want := `h_seconds_bucket{le="1"} 2
h_seconds_bucket{le="2"} 4
h_seconds_bucket{le="4"} 6
h_seconds_bucket{le="+Inf"} 7
h_seconds_sum 16.5
h_seconds_count 7
`
	if !strings.HasSuffix(got, want) {
		t.Fatalf("histogram:\n%s\nwant suffix:\n%s", got, want)
	}
}

func TestRegistrationPanics(t *testing.T) {
	for name, f := range map[string]func(r *Registry){
		"bad name":          func(r *Registry) { r.Counter("1x", "") },
		"bad label":         func(r *Registry) { r.Counter("x", "", "a-b") },
		"reserved label":    func(r *Registry) { r.Counter("x", "", "__a") },
		"duplicate label":   func(r *Registry) { r.Counter("x", "", "a", "a") },
		"le on a histogram": func(r *Registry) { r.Histogram("x", "", []float64{1}, "le") },
		"unsorted buckets":  func(r *Registry) { r.Histogram("x", "", []float64{2, 1}) },
		"no buckets":        func(r *Registry) { r.Histogram("x", "", nil) },
		"infinite bucket":   func(r *Registry) { r.Histogram("x", "", []float64{1, math.Inf(1)}) },
		"registered twice":  func(r *Registry) { r.Counter("x", ""); r.GaugeFunc("x", "", nil, nil) },
		"histogram suffix":  func(r *Registry) { r.Histogram("x", "", []float64{1}); r.Counter("x_count", "") },
		"wrong label count": func(r *Registry) { r.Counter("x", "", "a").Inc() },
		"wrong histogram labels": func(r *Registry) {
			r.Histogram("x", "", []float64{1}, "a").Observe(1, "a", "b")
		},
	} {
		t.Run(name, func(t *testing.T) {
			defer func() {
				if recover() == nil {
					t.Fatal("no panic")
				}
			}()
			f(NewRegistry())
		})
	}
}

func TestGaugeFuncWrongLabelCountIsDropped(t *testing.T) {
	r := NewRegistry()
	r.GaugeFunc("g", "h", []string{"a"}, func(set func(float64, ...string)) {
		set(1)                // wrong: dropped, the scrape goes on
		set(2, "x", "y")      // wrong
		set(3, "ok")          // right
		set(5, "also fine")   // right
		set(6, "ok")          // replaces 3
		set(7, "also fine")   // replaces 5
		set(8, "a", "b", "c") // wrong
	})
	if got, want := text(t, r), "# HELP g h\n# TYPE g gauge\ng{a=\"also fine\"} 7\ng{a=\"ok\"} 6\n"; got != want {
		t.Fatalf("got:\n%s\nwant:\n%s", got, want)
	}
}

func TestHandler(t *testing.T) {
	r := NewRegistry()
	r.Counter("x_total", "h").Inc()
	srv := httptest.NewServer(r.Handler())
	defer srv.Close()
	resp, err := http.Get(srv.URL)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	// Prometheus 3 refuses a scrape without a valid Content-Type.
	if ct := resp.Header.Get("Content-Type"); ct != "text/plain; version=0.0.4; charset=utf-8" {
		t.Fatalf("Content-Type %q", ct)
	}
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status %d", resp.StatusCode)
	}
}

func TestConcurrentUse(t *testing.T) {
	r := NewRegistry()
	c := r.Counter("c_total", "h", "k")
	h := r.Histogram("h_seconds", "h", []float64{1}, "k")
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for j := range 200 {
				k := strconv.Itoa((i + j) % 3)
				c.Inc(k)
				h.Observe(float64(j%3), k)
				if j%50 == 0 {
					var b strings.Builder
					_, _ = r.WriteTo(&b)
				}
			}
		})
	}
	wg.Wait()
	got := text(t, r)
	checkFormat(t, got)
	total := 0
	for line := range strings.Lines(got) {
		if strings.HasPrefix(line, "c_total{") {
			n, _ := strconv.Atoi(strings.TrimSpace(line[strings.LastIndex(line, " "):]))
			total += n
		}
	}
	if total != 8*200 {
		t.Fatalf("counted %d, want %d", total, 8*200)
	}
}

var (
	helpLine   = regexp.MustCompile(`^# HELP ([a-zA-Z_:][a-zA-Z0-9_:]*) (.*)$`)
	typeLine   = regexp.MustCompile(`^# TYPE ([a-zA-Z_:][a-zA-Z0-9_:]*) (counter|gauge|histogram)$`)
	sampleLine = regexp.MustCompile(`^([a-zA-Z_:][a-zA-Z0-9_:]*)(\{(?:[a-zA-Z_][a-zA-Z0-9_]*="(?:[^"\\\n]|\\[\\"n])*",?)*\})? (\S+)$`)
)

// checkFormat checks text against the rules of the text format: every
// family starts with HELP then TYPE, samples belong to the family just
// declared (with _bucket, _sum and _count for a histogram), each family
// appears once, label values are escaped and values parse as floats; a
// histogram's buckets are cumulative and end with le="+Inf" equal to
// _count.
func checkFormat(t *testing.T, text string) {
	t.Helper()
	seen := map[string]bool{}
	var family, typ string
	var lastBucket float64
	sc := bufio.NewScanner(strings.NewReader(text))
	for n := 1; sc.Scan(); n++ {
		line := sc.Text()
		if m := helpLine.FindStringSubmatch(line); m != nil {
			if seen[m[1]] {
				t.Fatalf("line %d: family %s declared twice", n, m[1])
			}
			seen[m[1]], family = true, m[1]
			if !sc.Scan() {
				t.Fatalf("line %d: HELP without TYPE", n)
			}
			n++
			tm := typeLine.FindStringSubmatch(sc.Text())
			if tm == nil || tm[1] != family {
				t.Fatalf("line %d: want TYPE of %s, got %q", n, family, sc.Text())
			}
			typ, lastBucket = tm[2], 0
			continue
		}
		m := sampleLine.FindStringSubmatch(line)
		if m == nil {
			t.Fatalf("line %d: not a sample: %q", n, line)
		}
		v, err := strconv.ParseFloat(m[3], 64)
		if err != nil {
			t.Fatalf("line %d: value %q: %v", n, m[3], err)
		}
		name := m[1]
		switch {
		case typ == "histogram" && name == family+"_bucket":
			if v < lastBucket {
				t.Fatalf("line %d: buckets not cumulative: %q", n, line)
			}
			lastBucket = v
		case typ == "histogram" && name == family+"_count":
			if !strings.Contains(m[2], `le=`) && v != lastBucket {
				t.Fatalf("line %d: _count %v != +Inf bucket %v", n, v, lastBucket)
			}
			lastBucket = 0
		case typ == "histogram" && name == family+"_sum":
		case typ != "histogram" && name == family:
		default:
			t.Fatalf("line %d: sample %s outside its family %s (%s)", n, name, family, typ)
		}
	}
}
