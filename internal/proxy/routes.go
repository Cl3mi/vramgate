package proxy

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"mime/multipart"
	"strings"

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
	// Document routes take JSON with an inline (base64) document: they have
	// the document limit, a larger limit for the rewritten response, and
	// count the pages processed.
	Document bool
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
	{Path: "/v1/ocr", Modalities: []catalog.Modality{catalog.ModalityDocument}, Document: true},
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
	errNoJSONModel        = errors.New(`request body must be JSON with a "model" field`)
	errNoMultipartModel   = errors.New(`request body must be multipart/form-data with a "model" field`)
	errAmbiguousJSONModel = errors.New(`request body has more than one "model" key`)
	errDuplicateModel     = errors.New("multipart body has more than one model field")
	errModelEncoding      = errors.New("the model field must not use a Content-Transfer-Encoding")
	errBadDisposition     = errors.New("multipart body has a part without a valid Content-Disposition")
)

// maxModelField bounds the multipart "model" value; model ids and aliases
// are at most 63 characters.
const maxModelField = 256

// model returns the model named in a request body for this route.
func (rt Route) model(contentType string, body []byte) (string, error) {
	if rt.Multipart {
		return multipartModel(contentType, body)
	}
	// encoding/json matches keys case-insensitively and the last one wins,
	// while other parsers may read a different one. Only an exact, single
	// "model" key is accepted, so the gateway and the runtime agree.
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(body, &fields); err != nil {
		return "", errNoJSONModel
	}
	for k := range fields {
		if k != "model" && strings.EqualFold(k, "model") {
			return "", errAmbiguousJSONModel
		}
	}
	var name string
	if err := json.Unmarshal(fields["model"], &name); err != nil || name == "" {
		return "", errNoJSONModel
	}
	return name, nil
}

// multipartModel returns the value of the "model" form field. A body with
// more than one such field, one with a transfer encoding that other parsers
// decode differently from Go, or one with a part whose Content-Disposition
// is repeated or that Go cannot parse (Go then sees no field name, where another parser may
// read "model") is rejected.
func multipartModel(contentType string, body []byte) (string, error) {
	mt, params, err := mime.ParseMediaType(contentType)
	if err != nil || mt != "multipart/form-data" || params["boundary"] == "" {
		return "", errNoMultipartModel
	}
	mr := multipart.NewReader(bytes.NewReader(body), params["boundary"])
	var model string
	found := false
	for {
		// NextRawPart: Go would decode quoted-printable parts, other parsers
		// read them raw.
		part, err := mr.NextRawPart()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return "", errNoMultipartModel
		}
		// ParseMediaType also fails on a repeated parameter.
		cd := part.Header.Values("Content-Disposition")
		if len(cd) != 1 {
			return "", errBadDisposition
		}
		if _, _, err := mime.ParseMediaType(cd[0]); err != nil {
			return "", errBadDisposition
		}
		if part.FormName() != "model" || part.FileName() != "" {
			continue
		}
		if found {
			return "", errDuplicateModel
		}
		switch strings.ToLower(strings.TrimSpace(part.Header.Get("Content-Transfer-Encoding"))) {
		case "", "none", "7bit", "8bit", "binary":
		default:
			return "", errModelEncoding
		}
		v, err := io.ReadAll(io.LimitReader(part, maxModelField+1))
		if err != nil || len(v) == 0 || len(v) > maxModelField {
			return "", errNoMultipartModel
		}
		model, found = string(v), true
	}
	if !found {
		return "", errNoMultipartModel
	}
	return model, nil
}
