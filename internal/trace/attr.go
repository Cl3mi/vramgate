package trace

import (
	"fmt"
	"sync/atomic"
)

// Key is a span attribute key. Only the keys below are recorded: a span
// never carries a prompt, a response, a header value or a key, because no
// key exists for one.
type Key string

// The attribute allowlist. Values are request metadata only.
const (
	HTTPMethod   Key = "http.request.method"
	HTTPRoute    Key = "http.route"
	HTTPStatus   Key = "http.response.status_code"
	HTTPBodySize Key = "http.request.body.size"
	// ModelRequested is the model id or alias the request named, recorded
	// only once it resolved: an unknown name is free text from the client.
	ModelRequested Key = "vramgate.model.requested"
	Model          Key = "vramgate.model"
	// Phase is the model's phase when the request arrived.
	Phase       Key = "vramgate.phase"
	Runtime     Key = "vramgate.runtime"
	MeasuredMiB Key = "vramgate.vram.measured_mib"
	// Evicted lists the models a load or wake pushed out (comma-separated).
	Evicted Key = "vramgate.evicted"
	// Reason is why an unload or sleep happened.
	Reason Key = "vramgate.reason"
	// By is the model whose load or wake an eviction made room for.
	By           Key = "vramgate.by"
	Images       Key = "vramgate.images"
	ImagesFailed Key = "vramgate.images.failed"
	// Pages is the number of pages a document request processed.
	Pages Key = "vramgate.pages"
	// ErrorType is the OpenAI error code or a short error class.
	ErrorType Key = "error.type"
)

var allowed = map[Key]bool{
	HTTPMethod: true, HTTPRoute: true, HTTPStatus: true, HTTPBodySize: true,
	ModelRequested: true, Model: true, Phase: true, Runtime: true, MeasuredMiB: true,
	Evicted: true, Reason: true, By: true, Images: true, ImagesFailed: true, ErrorType: true, Pages: true,
}

var strict atomic.Bool

// SetStrict makes an attribute outside the allowlist, or of a type OTLP
// cannot carry, panic instead of being dropped. Tests turn it on.
func SetStrict(on bool) { strict.Store(on) }

// Attr is one span attribute. Value is a string, int64, bool or float64.
type Attr struct {
	Key   Key
	Value any
}

// attr checks key and normalizes v; ok is false for an attribute to drop.
func attr(key Key, v any) (Attr, bool) {
	if !allowed[key] {
		if strict.Load() {
			panic(fmt.Sprintf("trace: attribute key %q is not in the allowlist", key))
		}
		return Attr{}, false
	}
	switch x := v.(type) {
	case string, int64, bool, float64:
		return Attr{Key: key, Value: x}, true
	case int:
		return Attr{Key: key, Value: int64(x)}, true
	}
	if strict.Load() {
		panic(fmt.Sprintf("trace: attribute %q has unsupported type %T", key, v))
	}
	return Attr{}, false
}
