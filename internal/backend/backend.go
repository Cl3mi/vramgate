// Package backend abstracts the container platform that runs model runtimes.
package backend

import (
	"context"
	"errors"
	"time"
)

// ErrNotFound means the container does not exist.
var ErrNotFound = errors.New("container not found")

// Mount is a host directory mounted into a runtime container. The Docker
// backend accepts only read-only mounts; callers must confine Source to the
// model store.
type Mount struct {
	Source   string
	Target   string
	ReadOnly bool
}

// Spec describes a runtime container to start.
type Spec struct {
	Name   string
	Image  string
	Cmd    []string
	Env    []string
	Labels map[string]string
	Mounts []Mount
	GPU    bool
	Port   int // container port the runtime listens on
	// Tmpfs adds writable in-memory mounts besides /tmp: target path to
	// size ("512m", "2g"). The root filesystem stays read-only.
	Tmpfs map[string]string `json:",omitempty"`
	// ShmMiB sizes /dev/shm; 0 keeps the platform default (64 MiB on Docker).
	ShmMiB int `json:",omitempty"`
	// MemoryMiB caps the container's RAM (swap stays off); 0 keeps the
	// backend's default.
	MemoryMiB int `json:",omitempty"`
	// Groups are supplementary group ids for the runtime's fixed non-root
	// user, for images whose files are readable only by their own group.
	// The uid does not change; gid 0 is refused.
	Groups []int `json:",omitempty"`
}

// Instance is a runtime container known to the backend.
type Instance struct {
	ID       string
	Name     string
	Labels   map[string]string
	Running  bool
	Endpoint string // base URL of the runtime, e.g. http://127.0.0.1:49153; empty when the container is not running
	// PID is the host process id of the container's main process; 0 when not
	// running or unknown (List does not report it, Inspect does). The pid is
	// in the Docker daemon's pid namespace, so it matches local /proc and
	// nvidia-smi pids only when the daemon is local and vramgate shares the
	// host pid namespace (not for a containerized vramgate without
	// --pid=host, a tcp:// remote daemon, or a Docker Desktop VM).
	PID int
}

// Backend starts and stops runtime containers.
type Backend interface {
	// Pull ensures the image is present locally, pulling it if needed.
	Pull(ctx context.Context, image string) error
	Start(ctx context.Context, spec Spec) (Instance, error)
	// Remove stops the container (waiting up to grace) and deletes it.
	// Removing a container that does not exist is not an error.
	Remove(ctx context.Context, id string, grace time.Duration) error
	// Inspect returns the current state of a container, or an error wrapping
	// ErrNotFound if it does not exist.
	Inspect(ctx context.Context, id string) (Instance, error)
	// List returns the containers carrying all the given labels.
	List(ctx context.Context, labels map[string]string) ([]Instance, error)
	// Logs returns the last tail lines of the container's output.
	Logs(ctx context.Context, id string, tail int) (string, error)
}
