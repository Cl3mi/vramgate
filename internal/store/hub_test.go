package store

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"testing"
	"time"
)

var testRev = strings.Repeat("c", 40)

func TestHFClientListFilesPaginatesAndMapsLFS(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if got := r.Header.Get("Authorization"); got != "Bearer tok" {
			t.Errorf("Authorization = %q, want Bearer tok", got)
		}
		if want := "/api/models/org/m/tree/" + testRev; r.URL.Path != want {
			t.Errorf("path = %q, want %q", r.URL.Path, want)
		}
		switch r.URL.Query().Get("cursor") {
		case "":
			w.Header().Set("Link", fmt.Sprintf(`<%s/api/models/org/m/tree/%s?recursive=true&cursor=p2>; rel="next"`, srv.URL, testRev))
			fmt.Fprint(w, `[{"type":"directory","path":"sub","oid":"x","size":0},
				{"type":"file","path":"README.md","size":5,"oid":"blob1"}]`)
		case "p2":
			fmt.Fprint(w, `[{"type":"file","path":"sub/w.gguf","size":10,"oid":"ptr",
				"lfs":{"oid":"sha-abc","size":10,"pointerSize":120}}]`)
		default:
			t.Errorf("unexpected cursor %q", r.URL.Query().Get("cursor"))
		}
	}))
	defer srv.Close()

	files, err := NewHFClient(srv.URL, "tok").ListFiles(context.Background(), "org/m", testRev)
	if err != nil {
		t.Fatalf("ListFiles: %v", err)
	}
	want := []HubFile{
		{Path: "README.md", Size: 5, BlobID: "blob1"},
		{Path: "sub/w.gguf", Size: 10, SHA256: "sha-abc", BlobID: "ptr"},
	}
	if !reflect.DeepEqual(files, want) {
		t.Fatalf("ListFiles = %+v, want %+v", files, want)
	}
}

func TestHFClientOpenHonoursRange(t *testing.T) {
	const content = "0123456789"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if want := "/org/m/resolve/" + testRev + "/dir/w%20x.gguf"; r.URL.EscapedPath() != want {
			t.Errorf("path = %q, want %q", r.URL.EscapedPath(), want)
		}
		http.ServeContent(w, r, "", time.Time{}, strings.NewReader(content))
	}))
	defer srv.Close()
	c := NewHFClient(srv.URL, "")

	for _, tc := range []struct {
		offset    int64
		wantStart int64
		wantBody  string
	}{
		{0, 0, content},
		{4, 4, "456789"},
	} {
		rc, start, err := c.Open(context.Background(), "org/m", testRev, "dir/w x.gguf", tc.offset)
		if err != nil {
			t.Fatalf("Open(offset %d): %v", tc.offset, err)
		}
		body, _ := io.ReadAll(rc)
		rc.Close()
		if start != tc.wantStart || string(body) != tc.wantBody {
			t.Fatalf("Open(offset %d) = start %d body %q, want %d %q", tc.offset, start, body, tc.wantStart, tc.wantBody)
		}
	}
}

func TestHFClientReportsHTTPErrors(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, "Repository not found", http.StatusNotFound)
	}))
	defer srv.Close()
	_, err := NewHFClient(srv.URL, "").ListFiles(context.Background(), "org/m", testRev)
	if err == nil || !strings.Contains(err.Error(), "404") {
		t.Fatalf("err = %v, want a 404 error", err)
	}
}

func TestHFClientRefusesForeignPaginationLink(t *testing.T) {
	evil := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("foreign server received a request")
	}))
	defer evil.Close()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", fmt.Sprintf(`<%s/api/models/org/m/tree/x?cursor=p2>; rel="next"`, evil.URL))
		fmt.Fprint(w, `[{"type":"file","path":"a","size":1,"oid":"b"}]`)
	}))
	defer srv.Close()
	_, err := NewHFClient(srv.URL, "tok").ListFiles(context.Background(), "org/m", testRev)
	if err == nil || !strings.Contains(err.Error(), "refusing pagination link") {
		t.Fatalf("err = %v, want refusing pagination link", err)
	}
}

func TestHFClientDetectsPaginationLoop(t *testing.T) {
	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Link", fmt.Sprintf(`<%s%s>; rel="next"`, srv.URL, r.URL.RequestURI()))
		fmt.Fprint(w, `[]`)
	}))
	defer srv.Close()
	_, err := NewHFClient(srv.URL, "").ListFiles(context.Background(), "org/m", testRev)
	if err == nil || !strings.Contains(err.Error(), "pagination loop") {
		t.Fatalf("err = %v, want pagination loop", err)
	}
}

func TestHubEndpointMustBeHTTPS(t *testing.T) {
	for _, u := range []string{"http://huggingface.co", "http://10.0.0.5:8080", "ftp://x", "http://localhost.evil.com"} {
		_, err := NewHFClient(u, "").ListFiles(context.Background(), "org/m", testRev)
		if err == nil || !strings.Contains(err.Error(), "must use https") {
			t.Errorf("%s: err = %v", u, err)
		}
	}
	for _, u := range []string{"https://huggingface.co", "http://127.0.0.1:1", "http://localhost:1", "http://[::1]:1"} {
		if c := NewHFClient(u, ""); c.baseErr != nil {
			t.Errorf("%s rejected: %v", u, c.baseErr)
		}
	}
}
