package catalog

import "testing"

func TestParseComputeCap(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want ComputeCap
	}{{"7.5", ComputeCap{7, 5}}, {"12.0", ComputeCap{12, 0}}, {"8.10", ComputeCap{8, 10}}} {
		got, err := ParseComputeCap(tc.in)
		if err != nil || got != tc.want {
			t.Errorf("ParseComputeCap(%q) = %v, %v; want %v", tc.in, got, err, tc.want)
		}
		if got.String() != tc.in {
			t.Errorf("String() = %q, want %q", got.String(), tc.in)
		}
	}
	for _, in := range []string{"", "7", "7.5.1", "a.b", "-1.0", "7.-5", " 7.5", "7.5 ", "+7.5"} {
		if c, err := ParseComputeCap(in); err == nil {
			t.Errorf("ParseComputeCap(%q) = %v, want an error", in, c)
		}
	}
}

func TestParseComputeRange(t *testing.T) {
	for _, in := range []string{"7.5", "7.5-12.0", "8.9+"} {
		r, err := ParseComputeRange(in)
		if err != nil {
			t.Errorf("ParseComputeRange(%q): %v", in, err)
			continue
		}
		if r.String() != in {
			t.Errorf("String() = %q, want %q", r.String(), in)
		}
	}
	if r, err := ParseComputeRange("7.5-7.5"); err != nil || r.String() != "7.5" {
		t.Errorf(`ParseComputeRange("7.5-7.5") = %v, %v; want 7.5`, r, err)
	}
	for _, in := range []string{"", "12.0-7.5", "7.5-", "-7.5", "+", "7.5+-8.0", "7.5-8.0+", "x"} {
		if r, err := ParseComputeRange(in); err == nil {
			t.Errorf("ParseComputeRange(%q) = %v, want an error", in, r)
		}
	}
}

func TestComputeRangeContains(t *testing.T) {
	cc := func(s string) ComputeCap {
		c, err := ParseComputeCap(s)
		if err != nil {
			t.Fatal(err)
		}
		return c
	}
	for _, tc := range []struct {
		r     string
		in    []string
		notIn []string
	}{
		{"8.9+", []string{"8.9", "9.0", "12.0"}, []string{"8.6", "7.5"}},
		{"7.5-12.0", []string{"7.5", "10.0", "12.0"}, []string{"7.0", "12.1"}},
		{"7.5", []string{"7.5"}, []string{"7.0", "8.0", "12.0"}},
		{"9.0+", []string{"9.0"}, []string{"8.10"}},
	} {
		r, err := ParseComputeRange(tc.r)
		if err != nil {
			t.Fatal(err)
		}
		for _, c := range tc.in {
			if !r.Contains(cc(c)) {
				t.Errorf("%s does not contain %s", tc.r, c)
			}
		}
		for _, c := range tc.notIn {
			if r.Contains(cc(c)) {
				t.Errorf("%s contains %s", tc.r, c)
			}
		}
	}
}

func TestModelComputeRange(t *testing.T) {
	m := validModel()
	if _, ok := m.ComputeRange(); ok {
		t.Error("unset compute reported ok")
	}
	m.Compute = "8.9+"
	if r, ok := m.ComputeRange(); !ok || r.String() != "8.9+" {
		t.Errorf("ComputeRange() = %v, %v", r, ok)
	}
}
