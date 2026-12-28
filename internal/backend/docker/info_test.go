package docker

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// The calls of vramgate doctor. GET /version is not one the orchestrator
// makes, so its test talks to a server of its own, outside the socket
// proxy allowlist check (TestMain).
func TestVersion(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/v1.45/version":
			_, _ = w.Write([]byte(`{"Version":"29.10.2","ApiVersion":"1.57","MinAPIVersion":"1.44","Os":"linux"}`))
		default:
			http.Error(w, `{"message":"page not found"}`, http.StatusNotFound)
		}
	}))
	defer srv.Close()
	c, err := NewClient("tcp://" + strings.TrimPrefix(srv.URL, "http://"))
	if err != nil {
		t.Fatal(err)
	}
	v, err := c.Version(context.Background())
	if err != nil || v != (Version{Version: "29.10.2", APIVersion: "1.57", MinAPIVersion: "1.44"}) {
		t.Fatalf("Version = %+v, %v", v, err)
	}

	tooOld := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"message":"client version 1.45 is too new. Maximum supported API version is 1.43"}`))
	}))
	defer tooOld.Close()
	c, _ = NewClient("tcp://" + strings.TrimPrefix(tooOld.URL, "http://"))
	var ae *APIError
	if _, err := c.Version(context.Background()); !errors.As(err, &ae) || ae.Status != http.StatusBadRequest || !strings.Contains(ae.Message, "too new") {
		t.Fatalf("old engine: %v", err)
	}
	if APIVersion != "1.45" {
		t.Fatalf("APIVersion %q", APIVersion)
	}
}

func TestHasImage(t *testing.T) {
	e, c := newEngine(t)
	ref := "ghcr.io/org/rt@" + digest
	e.images[ref] = true
	// A tag beside the digest is dropped, as for Pull.
	for _, r := range []string{ref, "ghcr.io/org/rt:v1@" + digest} {
		if ok, err := c.HasImage(context.Background(), r); err != nil || !ok {
			t.Errorf("HasImage(%s) = %v, %v", r, ok, err)
		}
	}
	if ok, err := c.HasImage(context.Background(), "ghcr.io/org/other@"+digest); err != nil || ok {
		t.Errorf("missing image: %v, %v", ok, err)
	}
	if len(e.pulled) != 0 {
		t.Errorf("HasImage pulled %v", e.pulled)
	}
}
