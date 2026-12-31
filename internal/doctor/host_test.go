package doctor

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"net/http"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/Cl3mi/vramgate/internal/backend/docker"
	"github.com/Cl3mi/vramgate/internal/catalog"
	"github.com/Cl3mi/vramgate/internal/health"
)

type fakeDocker struct {
	version    docker.Version
	versionErr error
	images     map[string]bool
	imageErr   error
}

func (d *fakeDocker) Version(context.Context) (docker.Version, error) { return d.version, d.versionErr }

func (d *fakeDocker) HasImage(_ context.Context, ref string) (bool, error) {
	return d.images[ref], d.imageErr
}

func TestCheckDocker(t *testing.T) {
	v := func(engine, api string) *fakeDocker {
		return &fakeDocker{version: docker.Version{Version: engine, APIVersion: api}}
	}
	for _, tc := range []struct {
		name   string
		env    Env
		status Status
		msg    string
	}{
		{"current", Env{Docker: v("29.10.2", "1.57")}, OK, "Docker 29.10.2 (API 1.57)"},
		{"API too old", Env{Docker: v("25.0.5", "1.44")}, Fail, "API 1.44"},
		{"before CDI by default", Env{Docker: v("27.5.1", "1.47")}, Warn, "27.5.1"},
		{"socket proxy", Env{Docker: &fakeDocker{versionErr: &docker.APIError{Status: http.StatusForbidden, Message: "forbidden"}}, DockerHost: "tcp://docker-proxy:2375"}, Warn, "refused /version"},
		{"unreachable", Env{Docker: &fakeDocker{versionErr: errors.New("dial unix /var/run/docker.sock: connect: permission denied")}, DockerHost: "unix:///var/run/docker.sock"}, Fail, "permission denied"},
		{"bad --docker-host", Env{DockerErr: errors.New(`unsupported docker host scheme "ssh"`)}, Fail, "ssh"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkDocker, &tc.env), tc.status, tc.msg)
		})
	}
}

// TestCheckDockerTooOldOrTooNew: an Engine refuses API 1.45 when it is
// older than that (the client's version is too new for it), or when it
// no longer serves it (too old for it). Only the first is fixed by an
// update.
func TestCheckDockerTooOldOrTooNew(t *testing.T) {
	refuses := func(msg string) *fakeDocker {
		return &fakeDocker{versionErr: &docker.APIError{Status: http.StatusBadRequest, Message: msg}}
	}
	for _, tc := range []struct {
		name     string
		docker   *fakeDocker
		msg, fix string
	}{
		{"too old", refuses("client version 1.45 is too new. Maximum supported API version is 1.43"), "Docker is too old for Engine API 1.45", "update Docker"},
		{"too new", refuses("client version 1.45 is too old. Minimum supported API version is 1.47, please upgrade your client to a newer version"), "Docker is too new for Engine API 1.45", "minimum API version"},
		{"neither said", refuses("bad request"), "Docker refuses Engine API 1.45: bad request", "update Docker"},
		{"minimum above", &fakeDocker{version: docker.Version{Version: "31.0.0", APIVersion: "1.60", MinAPIVersion: "1.47"}}, "too new for Engine API 1.45", "minimum API version"},
		{"maximum below", &fakeDocker{version: docker.Version{Version: "25.0.5", APIVersion: "1.44", MinAPIVersion: "1.24"}}, "too old for Engine API 1.45", "update Docker"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := run(t, checkDocker, &Env{Docker: tc.docker})
			if r.Status != Fail || !strings.Contains(r.Message, tc.msg) || !strings.Contains(r.Fix, tc.fix) {
				t.Fatalf("got %s %q, fix %q; want fail with %q, fix with %q", r.Status, r.Message, r.Fix, tc.msg, tc.fix)
			}
		})
	}
}

func TestCheckDisk(t *testing.T) {
	store := t.TempDir()
	free := func(n uint64) func(string) (uint64, error) { return func(string) (uint64, error) { return n, nil } }
	for _, tc := range []struct {
		name   string
		env    Env
		status Status
		msg    string
	}{
		{"plenty", Env{StoreDir: store, FreeBytes: free(500 << 30)}, OK, "500.0 GiB free"},
		{"low", Env{StoreDir: store, FreeBytes: free(12 << 30)}, Warn, "12.0 GiB free"},
		{"store not created yet", Env{StoreDir: filepath.Join(store, "a", "models"), FreeBytes: free(100 << 30)}, OK, "does not exist yet"},
		{"statfs fails", Env{StoreDir: store, FreeBytes: func(string) (uint64, error) { return 0, errors.New("statfs: EIO") }}, Warn, "EIO"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkDisk, &tc.env), tc.status, tc.msg)
		})
	}
	var asked string
	run(t, checkDisk, &Env{StoreDir: filepath.Join(store, "a", "models"), FreeBytes: func(p string) (uint64, error) { asked = p; return 1 << 40, nil }})
	if asked != store {
		t.Errorf("free space asked for %s, want the nearest existing directory %s", asked, store)
	}
}

func TestCheckClock(t *testing.T) {
	date := func(d time.Time, err error) func(context.Context, string) (time.Time, error) {
		return func(context.Context, string) (time.Time, error) { return d, err }
	}
	for _, tc := range []struct {
		name   string
		env    Env
		status Status
		msg    string
	}{
		{"offline", Env{TimeURL: "https://huggingface.co"}, Skip, "--online"},
		{"in sync", Env{Online: true, TimeURL: "https://huggingface.co", HTTPDate: date(now.Add(-2*time.Second), nil)}, OK, "2s"},
		{"drifting", Env{Online: true, TimeURL: "https://huggingface.co", HTTPDate: date(now.Add(2*time.Minute), nil)}, Warn, "2m0s behind"},
		{"far off", Env{Online: true, TimeURL: "https://huggingface.co", HTTPDate: date(now.Add(-time.Hour), nil)}, Fail, "1h0m0s ahead"},
		{"no answer", Env{Online: true, TimeURL: "https://huggingface.co", HTTPDate: date(time.Time{}, errors.New("dial tcp: i/o timeout"))}, Warn, "i/o timeout"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkClock, &tc.env), tc.status, tc.msg)
		})
	}
}

func TestCheckCatalog(t *testing.T) {
	good := writeCatalog(t, testCatalog)
	for _, tc := range []struct {
		name     string
		path     string
		validate error
		status   Status
		msg      string
	}{
		{"valid", good, nil, OK, "2 models, 1 alias"},
		{"adapter refuses", good, errors.New("model qwen: vram_estimate_mib exceeds the GPU"), Fail, "exceeds the GPU"},
		{"invalid", writeCatalog(t, "version: 1\nmodels:\n  - id: Bad\n"), nil, Fail, "Bad"},
		{"missing", filepath.Join(t.TempDir(), "none.yaml"), nil, Fail, "none.yaml"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := &Env{CatalogPath: tc.path, ValidateCatalog: func(context.Context, *catalog.Catalog, int) error { return tc.validate }}
			expect(t, run(t, checkCatalog, env), tc.status, tc.msg)
		})
	}
}

func TestCheckImages(t *testing.T) {
	good := writeCatalog(t, testCatalog)
	for _, tc := range []struct {
		name   string
		env    Env
		status Status
		msg    string
	}{
		{"all local", Env{CatalogPath: good, Docker: &fakeDocker{images: map[string]bool{imageA: true, imageB: true}}}, OK, "all 2 runtime images are local"},
		{"one missing", Env{CatalogPath: good, Docker: &fakeDocker{images: map[string]bool{imageA: true}}}, Warn, "1 of 2 runtime images"},
		{"docker fails", Env{CatalogPath: good, Docker: &fakeDocker{imageErr: errors.New("connection refused")}}, Warn, "connection refused"},
		{"no docker", Env{CatalogPath: good, DockerErr: errors.New("bad host")}, Skip, "Docker"},
		{"no catalog", Env{CatalogPath: filepath.Join(t.TempDir(), "none.yaml"), Docker: &fakeDocker{}}, Skip, "catalog"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkImages, &tc.env), tc.status, tc.msg)
		})
	}
}

func TestCheckGateway(t *testing.T) {
	report := func(r health.Report, err error) func(context.Context) (health.Report, error) {
		return func(context.Context) (health.Report, error) { return r, err }
	}
	for _, tc := range []struct {
		name   string
		health func(context.Context) (health.Report, error)
		status Status
		msg    string
	}{
		{"ok", report(health.Report{Status: health.OK, MTLS: "required"}, nil), OK, "ok (mTLS required)"},
		{"degraded", report(health.Report{Status: health.Degraded, MTLS: "permissive", Reasons: []string{"mTLS is permissive"}}, nil), Warn, "mTLS is permissive"},
		{"failing", report(health.Report{Status: health.Failing, Reasons: []string{"certificate caddy expired"}}, nil), Fail, "caddy expired"},
		{"not running", report(health.Report{}, fmt.Errorf("admin socket: %w (is `vramgate serve` running?)", fs.ErrNotExist)), Skip, "no gateway"},
		{"refused", report(health.Report{}, fmt.Errorf("admin socket: dial: %w", syscall.ECONNREFUSED)), Skip, "no gateway"},
		{"no permission", report(health.Report{}, errors.New("permission denied on admin socket /run/vramgate/admin.sock: add your user to its group vramgate")), Warn, "its group vramgate"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			expect(t, run(t, checkGateway, &Env{AdminSocket: "/run/vramgate/admin.sock", Health: tc.health}), tc.status, tc.msg)
		})
	}
}
