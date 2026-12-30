package proxy

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/catalog"
)

type observed struct {
	model  string
	status int
	reason string
}

type fakeObserver struct {
	mu        sync.Mutex
	requests  []observed
	firstByte []string
}

func (o *fakeObserver) Request(model string, status int, reason string, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d <= 0 {
		panic("non-positive duration")
	}
	o.requests = append(o.requests, observed{model, status, reason})
}

func (o *fakeObserver) FirstByte(model string, d time.Duration) {
	o.mu.Lock()
	defer o.mu.Unlock()
	if d <= 0 {
		panic("non-positive duration")
	}
	o.firstByte = append(o.firstByte, model)
}

func TestObserverSeesEveryRequest(t *testing.T) {
	ok := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { fmt.Fprint(w, `{}`) }))
	defer ok.Close()
	failing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { http.Error(w, "boom", http.StatusInternalServerError) }))
	defer failing.Close()
	chat := catalog.Model{ID: "qwen", Modality: catalog.ModalityChat}
	for _, tc := range []struct {
		name string
		path string
		body string
		res  *fakeResolver
		want observed
	}{
		// The model label is the catalog id the alias resolved to.
		{"alias", "/v1/chat/completions", `{"model":"chat"}`, &fakeResolver{model: chat, target: Target{Endpoint: ok.URL}}, observed{"qwen", 200, ""}},
		{"unknown endpoint", "/v1/nope", `{"model":"chat"}`, &fakeResolver{model: chat}, observed{"", 404, "not_found"}},
		{"bad body", "/v1/chat/completions", `not json`, &fakeResolver{model: chat}, observed{"", 400, "invalid_request"}},
		// A name the catalog does not know never becomes a label value.
		{"unknown model", "/v1/chat/completions", `{"model":"made-up"}`, &fakeResolver{lookupErr: fmt.Errorf("%w: made-up", ErrUnknownModel)}, observed{"", 404, "model_not_found"}},
		{"wrong modality", "/v1/embeddings", `{"model":"chat"}`, &fakeResolver{model: chat}, observed{"qwen", 400, "unsupported_model"}},
		{"queue full", "/v1/chat/completions", `{"model":"chat"}`, &fakeResolver{model: chat, err: ErrQueueFull}, observed{"qwen", 429, "queue_full"}},
		{"runtime error", "/v1/chat/completions", `{"model":"chat"}`, &fakeResolver{model: chat, target: Target{Endpoint: failing.URL}}, observed{"qwen", 500, "upstream_error"}},
		// A swap between Lookup and Ensure: the admitted model counts.
		{"swapped", "/v1/chat/completions", `{"model":"chat"}`, &fakeResolver{model: chat, target: Target{Endpoint: ok.URL, Model: catalog.Model{ID: "qwen-b", Modality: catalog.ModalityChat}}}, observed{"qwen-b", 200, ""}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			obs := &fakeObserver{}
			req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
			req.Header.Set("Content-Type", "application/json")
			New(tc.res, discard).WithObserver(obs).ServeHTTP(httptest.NewRecorder(), req)
			if len(obs.requests) != 1 || obs.requests[0] != tc.want {
				t.Fatalf("observed %+v, want [%+v]", obs.requests, tc.want)
			}
			if len(obs.firstByte) != 0 {
				t.Fatalf("time to first byte reported for a response that is no stream: %v", obs.firstByte)
			}
		})
	}
}

func TestObserverTimeToFirstByteOfAStream(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
		for i := range 3 {
			fmt.Fprintf(w, "data: %d\n\n", i)
			w.(http.Flusher).Flush()
		}
	}))
	defer upstream.Close()
	obs := &fakeObserver{}
	res := &fakeResolver{model: catalog.Model{ID: "qwen", Modality: catalog.ModalityChat}, target: Target{Endpoint: upstream.URL}}
	front := httptest.NewServer(New(res, discard).WithObserver(obs))
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"chat","stream":true}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	front.Close() // waits for the handler
	if len(obs.firstByte) != 1 || obs.firstByte[0] != "qwen" {
		t.Fatalf("first byte reported %v, want once for qwen", obs.firstByte)
	}
	if len(obs.requests) != 1 || obs.requests[0] != (observed{"qwen", 200, ""}) {
		t.Fatalf("requests %+v", obs.requests)
	}
}

func TestObserverClientGone(t *testing.T) {
	obs := &fakeObserver{}
	res := &fakeResolver{model: catalog.Model{ID: "qwen", Modality: catalog.ModalityChat}, err: context.Canceled}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"chat"}`))
	New(res, discard).WithObserver(obs).ServeHTTP(httptest.NewRecorder(), req)
	if len(obs.requests) != 1 || obs.requests[0] != (observed{"qwen", StatusClientGone, ""}) {
		t.Fatalf("observed %+v, want qwen with %d", obs.requests, StatusClientGone)
	}
}

func TestTargetAnsweredGetsTheStatus(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		gone    bool
		want    []int
		release int
	}{
		{"success", 200, false, []int{200}, 1},
		{"runtime error", 500, false, []int{500}, 1},
		{"client gone", 200, true, nil, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(tc.status) }))
			defer upstream.Close()
			var got []int
			released := 0
			res := &fakeResolver{model: catalog.Model{ID: "qwen", Modality: catalog.ModalityChat}, target: Target{
				Endpoint: upstream.URL,
				Answered: func(status int) {
					if released > 0 {
						t.Error("Answered after Release")
					}
					got = append(got, status)
				},
				Release: func() { released++ },
			}}
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.gone {
				cancel()
			}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, "/v1/chat/completions", strings.NewReader(`{"model":"chat"}`))
			New(res, discard).ServeHTTP(httptest.NewRecorder(), req)
			if fmt.Sprint(got) != fmt.Sprint(tc.want) || released != tc.release {
				t.Fatalf("Answered %v, released %d; want %v, %d", got, released, tc.want, tc.release)
			}
		})
	}
}

// TestInterimResponseIsNotTheStatus: the reverse proxy passes on a 1xx
// (here 103 Early Hints) before the final status; the observer and
// Answered get the final one.
func TestInterimResponseIsNotTheStatus(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Link", "</style.css>; rel=preload")
		w.WriteHeader(http.StatusEarlyHints)
		w.WriteHeader(http.StatusCreated)
		fmt.Fprint(w, `{}`)
	}))
	defer upstream.Close()
	obs := &fakeObserver{}
	var answered []int
	res := &fakeResolver{model: catalog.Model{ID: "qwen", Modality: catalog.ModalityChat}, target: Target{
		Endpoint: upstream.URL,
		Answered: func(status int) { answered = append(answered, status) },
	}}
	front := httptest.NewServer(New(res, discard).WithObserver(obs))
	defer front.Close()
	resp, err := http.Post(front.URL+"/v1/chat/completions", "application/json", strings.NewReader(`{"model":"chat"}`))
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	front.Close() // waits for the handler
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("client got %d", resp.StatusCode)
	}
	if len(obs.requests) != 1 || obs.requests[0] != (observed{"qwen", http.StatusCreated, ""}) || fmt.Sprint(answered) != "[201]" {
		t.Fatalf("observed %+v, answered %v; want qwen with 201", obs.requests, answered)
	}
}
