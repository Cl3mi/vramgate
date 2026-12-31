package main

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"

	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/gpu"
)

func TestCheckGPU(t *testing.T) {
	cat, err := catalog.Parse([]byte(checkCatalogYAML))
	if err != nil {
		t.Fatal(err)
	}
	withInfo := func(cc string) gpu.GPU {
		f := gpu.NewFake(6144)
		f.SetInfo(gpu.Info{Name: "G", ComputeCap: cc, MemoryMiB: 6144, Driver: "1"})
		return f
	}
	for _, tc := range []struct {
		name    string
		g       gpu.GPU
		wantErr string
		wantLog string
	}{
		{"no GPU reader", nil, "", ""},
		{"no info", gpu.NewFake(6144), "", "level=WARN"},
		{"compute unknown", withInfo(""), "", "compute capability unknown"},
		{"other GPU", withInfo("12.0"), "a: its image runs on compute 7.5, the GPU has 12.0", ""},
		{"this GPU", withInfo("7.5"), "", "compute=7.5"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			err := checkGPU(context.Background(), tc.g, cat, slog.New(slog.NewTextHandler(&logs, nil)))
			switch {
			case tc.wantErr == "" && err != nil:
				t.Fatalf("checkGPU: %v", err)
			case tc.wantErr != "" && (err == nil || !strings.Contains(err.Error(), tc.wantErr) || !strings.Contains(err.Error(), "b:")):
				t.Fatalf("err = %v, want both models and %q", err, tc.wantErr)
			}
			if !strings.Contains(logs.String(), tc.wantLog) {
				t.Errorf("log lacks %q:\n%s", tc.wantLog, logs.String())
			}
		})
	}
}
