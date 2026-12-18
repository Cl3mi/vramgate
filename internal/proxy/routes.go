package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

// Route is one endpoint of the gateway's API.
type Route struct {
	// Path is the request path; the method is always POST.
	Path string
	// Modalities are the kinds of model the route reaches.
	Modalities []catalog.Modality
	// Multipart routes take multipart/form-data uploads with the model in
	// the "model" field; they have their own size limit. The others take
	// JSON with a "model" field.
	Multipart bool
}

// Routes are the only endpoints the proxy forwards. Every other path,
// including the runtimes' own admin endpoints (vLLM's /sleep and
// /collective_rpc, speaches' model downloads), never reaches a runtime.
var Routes = []Route{
	{Path: "/v1/chat/completions", Modalities: []catalog.Modality{catalog.ModalityChat, catalog.ModalityOCR}},
	{Path: "/v1/completions", Modalities: []catalog.Modality{catalog.ModalityChat}},
	{Path: "/v1/embeddings", Modalities: []catalog.Modality{catalog.ModalityEmbed}},
	{Path: "/v1/rerank", Modalities: []catalog.Modality{catalog.ModalityRerank}},
	{Path: "/v1/audio/transcriptions", Modalities: []catalog.Modality{catalog.ModalityASR}, Multipart: true},
}

// routeFor returns the route serving path.
func routeFor(path string) (Route, bool) {
	for _, rt := range Routes {
		if rt.Path == path {
			return rt, true
		}
	}
	return Route{}, false
}

var (
	errNoJSONModel      = errors.New(`request body must be JSON with a "model" field`)
	errNoMultipartModel = errors.New(`request body must be multipart/form-data with a "model" field`)
)

// maxModelField bounds the multipart "model" value; model ids and aliases
// are at most 63 characters.
const maxModelField = 256

// model returns the model named in a request body for this route.
func (rt Route) model(contentType string, body []byte) (string, error) {
	if rt.Multipart {
		return multipartModel(contentType, body)
	}
	var req struct {
		Model string `json:"model"`
	}
	if err := json.Unmarshal(body, &req); err != nil || req.Model == "" {
		return "", errNoJSONModel
	}
	return req.Model, nil
}

// multipartModel returns the value of the "model" form field.
func multipartModel(contentType string, body []byte) (string, error) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return "", errNoMultipartModel
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	for {
		part, err := mr.NextPart()
		if err != nil { // io.EOF: no model field
			return "", errNoMultipartModel
		}
		if part.FormName() != "model" || part.FileName() != "" {
			continue
		}
		v, err := io.ReadAll(io.LimitReader(part, maxModelField+1))
		if err != nil || len(v) == 0 || len(v) > maxModelField {
			return "", errNoMultipartModel
		}
		return string(v), nil
	}
}
