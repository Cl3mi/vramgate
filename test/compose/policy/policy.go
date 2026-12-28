package main

import (
	"fmt"
	"regexp"
	"slices"
	"strings"
)

// orchestratorService is the compose service of the vramgate orchestrator,
// the only container allowed in the host PID namespace (nvidia-smi lists
// the processes on the GPU only there; design §6.4, ADR 0006).
const orchestratorService = "vramgate"

const serviceLabel = "com.docker.compose.service"

var (
	digestRef = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
	imageID   = regexp.MustCompile(`^sha256:[0-9a-f]{64}$`)
)

// container is the part of `docker inspect` the policy reads.
type container struct {
	Name   string `json:"Name"`
	Image  string `json:"Image"` // the image ID
	Config struct {
		User   string            `json:"User"`
		Image  string            `json:"Image"` // the reference it was created from
		Labels map[string]string `json:"Labels"`
	} `json:"Config"`
	HostConfig struct {
		ReadonlyRootfs bool     `json:"ReadonlyRootfs"`
		CapAdd         []string `json:"CapAdd"`
		CapDrop        []string `json:"CapDrop"`
		SecurityOpt    []string `json:"SecurityOpt"`
		PidsLimit      *int64   `json:"PidsLimit"`
		Memory         int64    `json:"Memory"`
		Privileged     bool     `json:"Privileged"`
		NetworkMode    string   `json:"NetworkMode"`
		PidMode        string   `json:"PidMode"`
		GroupAdd       []string `json:"GroupAdd"`
	} `json:"HostConfig"`
}

func (c *container) name() string { return strings.TrimPrefix(c.Name, "/") }

// violation is one broken rule.
type violation struct {
	container, rule, detail string
}

func (v violation) String() string { return v.container + ": " + v.rule + ": " + v.detail }

// check returns the rules c breaks. local maps the references of locally
// built images to the image IDs they must run.
func check(c container, local map[string]string) []violation {
	var vs []violation
	bad := func(rule, format string, args ...any) {
		vs = append(vs, violation{c.name(), rule, fmt.Sprintf(format, args...)})
	}
	hc := c.HostConfig

	uid, gid, _ := strings.Cut(c.Config.User, ":")
	switch {
	case uid == "":
		bad("user", "no user set: the image's default, root unless the image sets one")
	case isRoot(uid):
		bad("user", "runs as %s", c.Config.User)
	case isRoot(gid):
		bad("user", "primary group root (%s)", c.Config.User)
	case slices.ContainsFunc(hc.GroupAdd, isRoot):
		bad("user", "supplementary group root (%v)", hc.GroupAdd)
	}
	if !hc.ReadonlyRootfs {
		bad("read-only", "the root filesystem is writable")
	}
	if !slices.ContainsFunc(hc.CapDrop, func(s string) bool { return strings.EqualFold(s, "ALL") }) {
		bad("cap-drop", "drops %v, not ALL", hc.CapDrop)
	}
	if len(hc.CapAdd) > 0 {
		bad("cap-add", "adds %s", strings.Join(hc.CapAdd, ", "))
	}
	if !slices.ContainsFunc(hc.SecurityOpt, isNoNewPrivileges) {
		bad("no-new-privileges", "security options %v", hc.SecurityOpt)
	}
	if hc.PidsLimit == nil || *hc.PidsLimit <= 0 {
		bad("pids-limit", "no pids limit")
	}
	if hc.Memory <= 0 {
		bad("memory-limit", "no memory limit")
	}
	if hc.Privileged {
		bad("privileged", "runs privileged")
	}
	if hc.NetworkMode == "host" {
		bad("host-network", "shares the host's network namespace")
	}
	if hc.PidMode == "host" && c.Config.Labels[serviceLabel] != orchestratorService {
		bad("host-pid", "shares the host's PID namespace (only the compose service %s may)", orchestratorService)
	}
	ref := c.Config.Image
	want, isLocal := local[ref]
	switch {
	case isLocal && c.Image != want:
		bad("image", "%s runs image %s, not the local build %s", ref, c.Image, want)
	case isLocal:
	case imageID.MatchString(ref) && ref != c.Image:
		bad("image", "created from %s but runs %s", ref, c.Image)
	case imageID.MatchString(ref), digestRef.MatchString(ref):
	default:
		bad("image", "%s is pinned neither by digest nor, as a local build (-local), by image ID", ref)
	}
	return vs
}

func isRoot(s string) bool { return s == "0" || s == "root" }

// isNoNewPrivileges matches the forms Docker accepts for the option.
func isNoNewPrivileges(opt string) bool {
	switch opt {
	case "no-new-privileges", "no-new-privileges:true", "no-new-privileges=true":
		return true
	}
	return false
}
