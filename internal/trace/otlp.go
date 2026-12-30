package trace

import (
	"encoding/hex"
	"encoding/json"
	"strconv"
	"time"
)

// Resource describes this process in every export. service.name is always
// vramgate.
type Resource struct {
	Version  string
	Instance string
}

// The OTLP/JSON mapping of ExportTraceServiceRequest
// (opentelemetry-proto, trace/v1): ids are hex, 64-bit integers and
// timestamps are decimal strings, enums are numbers.
type (
	otlpRequest struct {
		ResourceSpans []otlpResourceSpans `json:"resourceSpans"`
	}
	otlpResourceSpans struct {
		Resource   otlpResource     `json:"resource"`
		ScopeSpans []otlpScopeSpans `json:"scopeSpans"`
	}
	otlpResource struct {
		Attributes []otlpKeyValue `json:"attributes"`
	}
	otlpScopeSpans struct {
		Scope otlpScope  `json:"scope"`
		Spans []otlpSpan `json:"spans"`
	}
	otlpScope struct {
		Name    string `json:"name"`
		Version string `json:"version,omitempty"`
	}
	otlpSpan struct {
		TraceID      string         `json:"traceId"`
		SpanID       string         `json:"spanId"`
		ParentSpanID string         `json:"parentSpanId,omitempty"`
		Name         string         `json:"name"`
		Kind         Kind           `json:"kind"`
		Start        string         `json:"startTimeUnixNano"`
		End          string         `json:"endTimeUnixNano"`
		Attributes   []otlpKeyValue `json:"attributes,omitempty"`
		Events       []otlpEvent    `json:"events,omitempty"`
		Status       *otlpStatus    `json:"status,omitempty"`
	}
	otlpEvent struct {
		Time string `json:"timeUnixNano"`
		Name string `json:"name"`
	}
	otlpStatus struct {
		Code int `json:"code"`
	}
	otlpKeyValue struct {
		Key   string    `json:"key"`
		Value otlpValue `json:"value"`
	}
	otlpValue struct {
		String *string  `json:"stringValue,omitempty"`
		Int    *string  `json:"intValue,omitempty"`
		Bool   *bool    `json:"boolValue,omitempty"`
		Double *float64 `json:"doubleValue,omitempty"`
	}
)

// statusError is STATUS_CODE_ERROR.
const statusError = 2

func encode(res Resource, spans []*SpanData) ([]byte, error) {
	out := make([]otlpSpan, 0, len(spans))
	for _, s := range spans {
		o := otlpSpan{
			TraceID: hex.EncodeToString(s.Ctx.TraceID[:]),
			SpanID:  hex.EncodeToString(s.Ctx.SpanID[:]),
			Name:    s.Name,
			Kind:    s.Kind,
			Start:   nanos(s.Start),
			End:     nanos(s.End),
		}
		if s.Parent != (SpanID{}) {
			o.ParentSpanID = hex.EncodeToString(s.Parent[:])
		}
		for _, a := range s.Attrs {
			o.Attributes = append(o.Attributes, keyValue(string(a.Key), a.Value))
		}
		for _, e := range s.Events {
			o.Events = append(o.Events, otlpEvent{Time: nanos(e.Time), Name: e.Name})
		}
		if s.Error {
			o.Status = &otlpStatus{Code: statusError}
		}
		out = append(out, o)
	}
	req := otlpRequest{ResourceSpans: []otlpResourceSpans{{
		Resource: otlpResource{Attributes: []otlpKeyValue{
			keyValue("service.name", "vramgate"),
			keyValue("service.version", res.Version),
			keyValue("vramgate.instance", res.Instance),
		}},
		ScopeSpans: []otlpScopeSpans{{Scope: otlpScope{Name: "vramgate", Version: res.Version}, Spans: out}},
	}}}
	return json.Marshal(req)
}

func nanos(t time.Time) string { return strconv.FormatInt(t.UnixNano(), 10) }

func keyValue(key string, v any) otlpKeyValue {
	kv := otlpKeyValue{Key: key}
	switch x := v.(type) {
	case string:
		kv.Value.String = &x
	case int64:
		s := strconv.FormatInt(x, 10)
		kv.Value.Int = &s
	case bool:
		kv.Value.Bool = &x
	case float64:
		kv.Value.Double = &x
	}
	return kv
}
