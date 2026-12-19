// Command fakeruntime serves the fake runtime (package fakeruntime) in a
// container, so that the compose test runs the real adapters without a GPU.
// It accepts whatever command line and environment an adapter gives its
// runtime: it listens on the port of "--port <n>" (llama.cpp, TEI, vLLM),
// else of $UVICORN_PORT (speaches), else 8000, and ignores every other
// argument. FAKE_* settings come from the environment and from FAKE_*=value
// arguments (catalog args), which win.
package main

import (
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/Cl3mi/vramgate/test/fakeruntime"
)

func main() {
	port, cfg, err := parse(os.Args[1:], os.Environ())
	if err != nil {
		log.Fatal(err)
	}
	srv := &http.Server{
		Addr:              ":" + strconv.Itoa(port),
		Handler:           fakeruntime.New(cfg),
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("fakeruntime listening on %s", srv.Addr)
	log.Fatal(srv.ListenAndServe())
}

// parse returns the port to listen on and the fake's settings.
func parse(args, env []string) (int, fakeruntime.Config, error) {
	port, err := listenPort(args, env)
	if err != nil {
		return 0, fakeruntime.Config{}, err
	}
	settings := slices.Clone(env) // later values win
	for _, a := range args {
		if strings.HasPrefix(a, "FAKE_") {
			settings = append(settings, a)
		}
	}
	cfg, err := fakeruntime.ParseEnv(settings)
	if err != nil {
		return 0, fakeruntime.Config{}, err
	}
	if cfg.Name == "" {
		cfg.Name = "fakeruntime"
	}
	return port, cfg, nil
}

func listenPort(args, env []string) (int, error) {
	value, found := "", false
	for i, a := range args {
		if v, ok := strings.CutPrefix(a, "--port="); ok {
			value, found = v, true
			break
		}
		if a == "--port" {
			if i+1 == len(args) {
				return 0, errors.New("--port needs a value")
			}
			value, found = args[i+1], true
			break
		}
	}
	if !found {
		for _, kv := range env {
			if v, ok := strings.CutPrefix(kv, "UVICORN_PORT="); ok {
				value, found = v, true
			}
		}
	}
	if !found {
		return 8000, nil
	}
	port, err := strconv.Atoi(value)
	if err != nil || port < 1 || port > 65535 {
		return 0, fmt.Errorf("invalid port %q", value)
	}
	return port, nil
}
