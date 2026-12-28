package proxy

import (
	"mime"
	"net/http"
	"time"
)

// Observer is told about every request the handler serves, for metrics.
// Its methods run on the handler goroutine and must not block.
type Observer interface {
	// Request reports a finished request: the catalog id of the model it
	// was for ("" when it names none the catalog has), the status the
	// client got (StatusClientGone if it went away before an answer) and
	// how long the exchange took, a streamed response included.
	Request(model string, status int, d time.Duration)
	// FirstByte reports the time from a request's arrival to the first
	// byte of its streamed (text/event-stream) response.
	FirstByte(model string, d time.Duration)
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
	model    string // the catalog id, once the request names one
	status   int    // the first final status written, 0 before
	answered bool   // a body byte has been written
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
		if r.obs != nil && isEventStream(r.Header().Get("Content-Type")) {
			r.obs.FirstByte(r.model, time.Since(r.began))
		}
	}
	return r.ResponseWriter.Write(p)
}

func (r *recorder) Unwrap() http.ResponseWriter { return r.ResponseWriter }

// done reports the request to the observer. A handler that wrote nothing
// is answered 200 by net/http, unless the client is gone.
func (r *recorder) done(req *http.Request) {
	if r.obs == nil {
		return
	}
	status := r.status
	if status == 0 {
		status = http.StatusOK
		if req.Context().Err() != nil {
			status = StatusClientGone
		}
	}
	r.obs.Request(r.model, status, time.Since(r.began))
}

func isEventStream(contentType string) bool {
	mt, _, err := mime.ParseMediaType(contentType)
	return err == nil && mt == "text/event-stream"
}
