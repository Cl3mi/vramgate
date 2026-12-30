package proxy

import (
	"mime"
	"net/http"
	"time"

	"github.com/Cl3mi/vramgate/internal/trace"
)

// Observer is told about every request the handler serves, for metrics.
// Its methods run on the handler goroutine and must not block.
type Observer interface {
	// Request reports a finished request: the catalog id of the model it
	// was for ("" when it names none the catalog has), the status the
	// client got (StatusClientGone if it went away before an answer), why
	// it failed (the OpenAI error code vramgate answered, "upstream_error"
	// for an error status of the runtime, "" otherwise) and how long the
	// exchange took, a streamed response included.
	Request(model string, status int, reason string, d time.Duration)
	// FirstByte reports the time from a request's arrival to the first
	// byte of its streamed (text/event-stream) response.
	FirstByte(model string, d time.Duration)
}

// PageObserver is optionally implemented by an Observer that counts the
// pages of document requests.
type PageObserver interface {
	// Pages reports the pages a successful document request processed.
	Pages(model string, n int)
}

// StatusClientGone is the status an Observer gets for a request whose
// client went away before it was answered (nginx's convention).
const StatusClientGone = 499

// WithObserver makes h report every request to o and returns h.
func (h *Handler) WithObserver(o Observer) *Handler {
	h.obs = o
	return h
}

// recorder notes the status of a response and reports the first byte of
// an event stream. It unwraps for http.ResponseController, so flushing
// server-sent events still reaches the connection.
type recorder struct {
	http.ResponseWriter
	obs      Observer
	began    time.Time
	model    string      // the catalog id, once the request names one
	status   int         // the first final status written, 0 before
	reason   string      // the error code written (WriteError), "" before
	answered bool        // a body byte has been written
	span     *trace.Span // the request span; nil when not tracing
	runtime  *trace.Span // the runtime call's span while it runs
}

// setReason notes the error code of the answer; the first one counts.
func (r *recorder) setReason(code string) {
	if r.reason == "" {
		r.reason = code
	}
}

func (r *recorder) WriteHeader(code int) {
	if r.status == 0 && code >= http.StatusOK { // 1xx are interim
		r.status = code
	}
	r.ResponseWriter.WriteHeader(code)
}

func (r *recorder) Write(p []byte) (int, error) {
	if r.status == 0 {
		r.status = http.StatusOK
	}
	if !r.answered && len(p) > 0 {
		r.answered = true
		r.runtime.Event("first_byte")
		if r.obs != nil && isEventStream(r.Header().Get("Content-Type")) {
			r.obs.FirstByte(r.model, time.Since(r.began))
		}
	}
	return r.ResponseWriter.Write(p)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// done reports the request to the observer and ends its span. A handler
// that wrote nothing is answered 200 by net/http, unless the client is
// gone.
func (r *recorder) done(req *http.Request) {
	status := r.status
	if status == 0 {
		status = http.StatusOK
		if req.Context().Err() != nil {
			status = StatusClientGone
		}
	}
	if r.span != nil {
		r.span.SetAttr(trace.HTTPStatus, status)
		if r.model != "" {
			r.span.SetAttr(trace.Model, r.model)
		}
		if r.reason != "" {
			r.span.SetError(r.reason)
		}
		r.span.End()
	}
	if r.obs != nil {
		r.obs.Request(r.model, status, r.reason, time.Since(r.began))
	}
}

func isEventStream(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "text/event-stream"
}
