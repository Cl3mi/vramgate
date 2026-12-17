package integration

import (
	"context"
	"io"
	"net/http"
	"strings"
	"testing"
)

// BenchmarkGatewayOverhead measures one non-streamed chat request against a
// ready model, once straight to the runtime and once through the scheduler
// and proxy. The difference is what vramgate adds per request.
func BenchmarkGatewayOverhead(b *testing.B) {
	s := newStack(b, 8192, map[string][]string{"a": {"FAKE_VRAM_MIB=900"}})
	s.mustChat("a") // load a; it stays ready
	insts, err := s.be.List(context.Background(), map[string]string{"vramgate.model": "a"})
	if err != nil || len(insts) != 1 {
		b.Fatalf("runtime of a: %v, %d instances", err, len(insts))
	}
	for _, tc := range []struct{ name, url string }{
		{"direct", insts[0].Endpoint},
		{"gateway", s.front.URL},
	} {
		b.Run(tc.name, func(b *testing.B) {
			for b.Loop() {
				post(b, tc.url+"/v1/chat/completions", `{"model":"a","messages":[]}`)
			}
		})
	}
}

func post(b *testing.B, url, body string) {
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		b.Fatal(err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		b.Fatalf("%s: %s", url, resp.Status)
	}
}
