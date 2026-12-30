package doctor

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/Cl3mi/vramgate/internal/backend/docker"
	"github.com/Cl3mi/vramgate/internal/catalog"
)

// Docker 28.2 turned CDI on by default; runtimes get the GPU as the CDI
// device nvidia.com/gpu=all.
const cdiDefaultMajor, cdiDefaultMinor = 28, 2

const updateDocker = "update Docker to 26 or later (Engine API " + docker.APIVersion + ")"

// tooNewFix: a Docker that no longer serves API 1.45 is not fixed by an
// update.
const tooNewFix = "vramgate speaks Engine API " + docker.APIVersion + ": run a Docker whose minimum API version (docker version shows it) is " +
	docker.APIVersion + " or lower, or a vramgate built for a newer API"

// checkDocker: the Engine at --docker-host speaks API 1.45, and CDI is on.
func checkDocker(ctx context.Context, env *Env) Result {
	if env.Docker == nil {
		return Result{Status: Fail, Message: fmt.Sprintf("--docker-host: %v", env.DockerErr), Fix: "pass --docker-host unix:///var/run/docker.sock or tcp://<host>:<port>"}
	}
	v, err := env.Docker.Version(ctx)
	var ae *docker.APIError
	switch {
	case errors.As(err, &ae) && ae.Status == http.StatusForbidden:
		return Result{Status: Warn, Message: fmt.Sprintf("the Docker API at %s refused /version (a socket proxy allows only the orchestrator's calls)", env.DockerHost),
			Fix: "run doctor on the host against the Docker socket (--docker-host unix:///var/run/docker.sock)"}
	case errors.As(err, &ae) && ae.Status == http.StatusBadRequest:
		// The Engine's words: the client's version "is too new" for an older
		// Engine, "is too old" for one that has dropped it.
		switch {
		case strings.Contains(ae.Message, "too new"):
			return Result{Status: Fail, Message: fmt.Sprintf("Docker is too old for Engine API %s: %s", docker.APIVersion, ae.Message), Fix: updateDocker}
		case strings.Contains(ae.Message, "too old"):
			return Result{Status: Fail, Message: fmt.Sprintf("Docker is too new for Engine API %s: %s", docker.APIVersion, ae.Message), Fix: tooNewFix}
		}
		return Result{Status: Fail, Message: fmt.Sprintf("Docker refuses Engine API %s: %s", docker.APIVersion, ae.Message), Fix: updateDocker}
	case err != nil:
		return Result{Status: Fail, Message: fmt.Sprintf("Docker unreachable at %s: %v", env.DockerHost, err),
			Fix: "start Docker, check --docker-host (or DOCKER_HOST), and that your user may use the socket (the docker group)"}
	}
	msg := fmt.Sprintf("Docker %s (API %s)", v.Version, v.APIVersion)
	if major, minor, ok := majorMinor(v.APIVersion); !ok || !atLeast(major, minor, docker.APIVersion) {
		return Result{Status: Fail, Message: msg + ": too old for Engine API " + docker.APIVersion + ", which vramgate speaks", Fix: updateDocker}
	}
	if _, _, ok := majorMinor(v.MinAPIVersion); ok && !atLeast(wantMajor, wantMinor, v.MinAPIVersion) {
		return Result{Status: Fail, Message: fmt.Sprintf("%s: too new for Engine API %s, which vramgate speaks (its minimum is %s)", msg, docker.APIVersion, v.MinAPIVersion),
			Fix: tooNewFix}
	}
	if major, minor, ok := majorMinor(v.Version); ok && (major < cdiDefaultMajor || (major == cdiDefaultMajor && minor < cdiDefaultMinor)) {
		return Result{Status: Warn, Message: msg + fmt.Sprintf(": CDI, the runtimes' GPU device, is on by default only from Docker %d.%d", cdiDefaultMajor, cdiDefaultMinor),
			Fix: `make sure /etc/docker/daemon.json has {"features": {"cdi": true}} (then restart Docker), or update Docker`}
	}
	return Result{Status: OK, Message: msg}
}

// majorMinor parses the first two numbers of a version ("28.2.0-rc.1").
func majorMinor(v string) (int, int, bool) {
	parts := strings.SplitN(v, ".", 3)
	if len(parts) < 2 {
		return 0, 0, false
	}
	major, err1 := strconv.Atoi(parts[0])
	minor, err2 := strconv.Atoi(strings.TrimRightFunc(parts[1], func(r rune) bool { return r < '0' || r > '9' }))
	return major, minor, err1 == nil && err2 == nil
}

// wantMajor, wantMinor are docker.APIVersion.
var wantMajor, wantMinor, _ = majorMinor(docker.APIVersion)

// atLeast reports whether major.minor is want ("1.45") or later.
func atLeast(major, minor int, want string) bool {
	wm, wn, _ := majorMinor(want)
	return major > wm || (major == wm && minor >= wn)
}

// checkImages: every runtime image of the catalog is already local, so no
// first load waits for a pull of several GB.
func checkImages(ctx context.Context, env *Env) Result {
	cat, err := catalog.Load(env.CatalogPath)
	if err != nil {
		return Result{Status: Skip, Message: "the catalog does not load (see the catalog check)"}
	}
	if env.Docker == nil {
		return Result{Status: Skip, Message: "Docker is not usable (see the docker check)"}
	}
	var images []string
	for _, m := range cat.Models {
		if !slices.Contains(images, m.Image) {
			images = append(images, m.Image)
		}
	}
	slices.Sort(images)
	var missing []string
	for _, ref := range images {
		ok, err := env.Docker.HasImage(ctx, ref)
		if err != nil {
			return Result{Status: Warn, Message: fmt.Sprintf("cannot inspect %s: %v", ref, err), Fix: "see the docker check"}
		}
		if !ok {
			missing = append(missing, ref)
		}
	}
	if len(missing) > 0 {
		return Result{Status: Warn, Message: fmt.Sprintf("%d of %d runtime images are not local: %s", len(missing), len(images), strings.Join(missing, ", ")),
			Fix: "serve pulls the images of pulled models at startup (--prefetch-images), otherwise a model's first load does (minutes; the request may time out meanwhile); pull them now: docker pull " + strings.Join(missing, " && docker pull ")}
	}
	return Result{Status: OK, Message: fmt.Sprintf("all %d runtime images are local", len(images))}
}
