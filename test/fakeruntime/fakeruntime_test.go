package fakeruntime

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestParseEnv(t *testing.T) {
	c, err := ParseEnv([]string{"FAKE_LOAD_DELAY=50ms", "FAKE_TOKEN_DELAY=1ms", "FAKE_FAIL_READY=1", "FAKE_VRAM_MIB=900", "OTHER=x"})
	if err != nil {
		t.Fatal(err)
	}
	if c.LoadDelay != 50*time.Millisecond || c.TokenDelay != time.Millisecond || !c.FailReady || c.VRAMMiB != 900 {
		t.Fatalf("config = %+v", c)
	}
	if _, err := ParseEnv([]string{"FAKE_VRAM_MIB=lots"}); err == nil {
		t.Fatal("bad value accepted")
	}
}

func TestHealthFollowsLoadDelay(t *testing.T) {
	srv := httptest.NewServer(New(Config{LoadDelay: 50 * time.Millisecond}))
	defer srv.Close()
	status := func() int {
		resp, err := http.Get(srv.URL + "/health")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		return resp.StatusCode
	}
	if s := status(); s != http.StatusServiceUnavailable {
		t.Fatalf("health during load = %d", s)
	}
	time.Sleep(60 * time.Millisecond)
	if s := status(); s != http.StatusOK {
		t.Fatalf("health after load = %d", s)
	}
}

func TestChatAndStream(t *testing.T) {
	srv := httptest.NewServer(New(Config{Name: "m1"}))
	defer srv.Close()
	for body, want := range map[string]string{
		`{"model":"x"}`:               `"model":"m1"`,
		`{"model":"x","stream":true}`: "data: [DONE]",
	} {
		resp, err := http.Post(srv.URL+"/v1/chat/completions", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		data, _ := io.ReadAll(resp.Body)
		resp.Body.Close()
		if !strings.Contains(string(data), want) {
			t.Errorf("%s: response %q lacks %q", body, data, want)
		}
	}
}
