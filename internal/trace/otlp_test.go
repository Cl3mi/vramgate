package trace

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"
	"time"
)

var update = flag.Bool("update", false, "rewrite the golden files")

func goldenSpans() []*SpanData {
	t0 := time.Unix(1767052800, 123456789).UTC()
	return []*SpanData{
		{
			Name: "POST /v1/chat/completions", Kind: Server,
			Ctx:   SpanContext{TraceID: TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36}, SpanID: SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7}, Sampled: true},
			Start: t0, End: t0.Add(1500 * time.Millisecond),
			Attrs: []Attr{{HTTPMethod, "POST"}, {HTTPStatus, int64(504)}, {Model, "chat"}, {ErrorType, "timeout"}},
			Error: true,
		},
		{
			Name: "vramgate.runtime", Kind: Client,
			Ctx:    SpanContext{TraceID: TraceID{0x4b, 0xf9, 0x2f, 0x35, 0x77, 0xb3, 0x4d, 0xa6, 0xa3, 0xce, 0x92, 0x9d, 0x0e, 0x0e, 0x47, 0x36}, SpanID: SpanID{1, 2, 3, 4, 5, 6, 7, 8}, Sampled: true},
			Parent: SpanID{0x00, 0xf0, 0x67, 0xaa, 0x0b, 0xa9, 0x02, 0xb7},
			Start:  t0.Add(time.Millisecond), End: t0.Add(time.Second),
			Attrs:  []Attr{{Runtime, "vllm"}, {MeasuredMiB, int64(1 << 40)}, {Key("vramgate.ratio"), 0.25}, {Key("vramgate.flag"), true}},
			Events: []Event{{Name: "first_byte", Time: t0.Add(200 * time.Millisecond)}},
		},
	}
}

func TestEncodeGolden(t *testing.T) {
	got, err := encode(Resource{Version: "1.2.3", Instance: "compose"}, goldenSpans())
	if err != nil {
		t.Fatal(err)
	}
	var pretty bytes.Buffer
	if err := json.Indent(&pretty, got, "", "  "); err != nil {
		t.Fatalf("not JSON: %v\n%s", err, got)
	}
	pretty.WriteByte('\n')
	path := filepath.Join("testdata", "export.golden.json")
	if *update {
		if err := os.WriteFile(path, pretty.Bytes(), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	want, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(pretty.Bytes(), want) {
		t.Fatalf("encoding differs from %s (go test -update rewrites it):\n%s", path, pretty.Bytes())
	}
}

// TestEncodeMapping checks the OTLP/JSON rules the golden file relies on,
// so that a rewritten golden file cannot drift from them unnoticed.
func TestEncodeMapping(t *testing.T) {
	got, err := encode(Resource{Version: "1.2.3", Instance: "compose"}, goldenSpans())
	if err != nil {
		t.Fatal(err)
	}
	var req struct {
		ResourceSpans []struct {
			Resource struct {
				Attributes []struct {
					Key   string         `json:"key"`
					Value map[string]any `json:"value"`
				} `json:"attributes"`
			} `json:"resource"`
			ScopeSpans []struct {
				Scope struct {
					Name string `json:"name"`
				} `json:"scope"`
				Spans []map[string]any `json:"spans"`
			} `json:"scopeSpans"`
		} `json:"resourceSpans"`
	}
	if err := json.Unmarshal(got, &req); err != nil {
		t.Fatal(err)
	}
	res := map[string]any{}
	for _, a := range req.ResourceSpans[0].Resource.Attributes {
		res[a.Key] = a.Value["stringValue"]
	}
	if res["service.name"] != "vramgate" || res["service.version"] != "1.2.3" || res["vramgate.instance"] != "compose" {
		t.Errorf("resource %v", res)
	}
	spans := req.ResourceSpans[0].ScopeSpans[0].Spans
	s0, s1 := spans[0], spans[1]
	checks := []struct {
		name      string
		got, want any
	}{
		{"traceId", s0["traceId"], "4bf92f3577b34da6a3ce929d0e0e4736"},
		{"spanId", s0["spanId"], "00f067aa0ba902b7"},
		{"root has no parentSpanId", s0["parentSpanId"], nil},
		{"parentSpanId", s1["parentSpanId"], "00f067aa0ba902b7"},
		{"kind server", s0["kind"], float64(2)},
		{"kind client", s1["kind"], float64(3)},
		{"start", s0["startTimeUnixNano"], "1767052800123456789"},
		{"end", s0["endTimeUnixNano"], "1767052801623456789"},
		{"error status", s0["status"].(map[string]any)["code"], float64(2)},
		{"no status when ok", s1["status"], nil},
	}
	for _, c := range checks {
		if c.got != c.want {
			t.Errorf("%s = %#v, want %#v", c.name, c.got, c.want)
		}
	}
	attrs := map[string]map[string]any{}
	for _, a := range s1["attributes"].([]any) {
		m := a.(map[string]any)
		attrs[m["key"].(string)] = m["value"].(map[string]any)
	}
	if attrs["vramgate.vram.measured_mib"]["intValue"] != "1099511627776" ||
		attrs["vramgate.ratio"]["doubleValue"] != 0.25 || attrs["vramgate.flag"]["boolValue"] != true ||
		attrs["vramgate.runtime"]["stringValue"] != "vllm" {
		t.Errorf("attribute values %v", attrs)
	}
	ev := s1["events"].([]any)[0].(map[string]any)
	if ev["name"] != "first_byte" || ev["timeUnixNano"] != "1767052800323456789" {
		t.Errorf("event %v", ev)
	}
}
