package proxy

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
)

// Errors that Resolver implementations wrap so the proxy answers with the
// right status. The full error message, including anything wrapped around
// these sentinels, is returned to API clients, so wrap only client-safe
// detail and log the rest.
var (
	ErrUnknownModel   = errors.New("unknown model")
	ErrModelNotPulled = errors.New("model weights are not in the local store")
	ErrUnavailable    = errors.New("model unavailable")
	ErrQueueFull      = errors.New("too many requests waiting for the model")
)

type errorBody struct {
	Error errorDetail `json:"error"`
}

type errorDetail struct {
	Message string  `json:"message"`
	Type    string  `json:"type"`
	Param   *string `json:"param"`
	Code    string  `json:"code"`
}

// WriteError writes an error in the OpenAI API error format.
func WriteError(w http.ResponseWriter, status int, code, msg string) {
	typ := "invalid_request_error"
	if status >= http.StatusInternalServerError {
		typ = "server_error"
	}
	if rs, ok := w.(interface{ setReason(string) }); ok {
		rs.setReason(code)
	}
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(errorBody{Error: errorDetail{Message: msg, Type: typ, Code: code}})
}

func writeResolveError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, ErrUnknownModel):
		WriteError(w, http.StatusNotFound, "model_not_found", err.Error())
	case errors.Is(err, ErrModelNotPulled):
		WriteError(w, http.StatusServiceUnavailable, "model_not_pulled", err.Error())
	case errors.Is(err, ErrQueueFull):
		w.Header().Set("Retry-After", "5")
		WriteError(w, http.StatusTooManyRequests, "queue_full", err.Error())
	case errors.Is(err, ErrUnavailable):
		w.Header().Set("Retry-After", "30")
		WriteError(w, http.StatusServiceUnavailable, "model_unavailable", err.Error())
	case errors.Is(err, context.Canceled):
		// The client is gone; there is nobody to answer.
	case errors.Is(err, context.DeadlineExceeded):
		WriteError(w, http.StatusGatewayTimeout, "timeout", "timed out waiting for the model")
	default:
		WriteError(w, http.StatusInternalServerError, "internal_error", "internal error")
	}
}
