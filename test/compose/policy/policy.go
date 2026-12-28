package main

import (
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

// orchestratorService is the compose service of the vramgate orchestrator,
// the only container allowed in the host PID namespace (nvidia-smi lists
// the processes on the GPU only there; design §6.4, ADR 0006).
const orchestratorService = "vramgate"

const serviceLabel = "com.docker.compose.service"

// sidecarClients are the compose services that run in their mTLS sidecar's
// network namespace (network_mode: service:<name>-sidecar): the only
// containers allowed to join another container's namespace.
var sidecarClients = []string{"caddy", "litellm"}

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
		IpcMode        string   `json:"IpcMode"`
		UTSMode        string   `json:"UTSMode"`
		UsernsMode     string   `json:"UsernsMode"`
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

	if detail := checkUser(c.Config.User, hc.GroupAdd); detail != "" {
		bad("user", "%s", detail)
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
	service := c.Config.Labels[serviceLabel]
	for _, ns := range []struct {
		kind, mode   string
		host, joined bool // allowed: the host's namespace, another container's
	}{
		{"network", hc.NetworkMode, false, slices.Contains(sidecarClients, service)},
		{"pid", hc.PidMode, service == orchestratorService, false},
		{"ipc", hc.IpcMode, false, false},
		{"uts", hc.UTSMode, false, false},
		{"userns", hc.UsernsMode, false, false},
	} {
		other, joins := strings.CutPrefix(ns.mode, "container:")
		switch {
		case ns.mode == "host" && !ns.host:
			bad("host-"+ns.kind, "shares the host's %s namespace", ns.kind)
		case joins && !ns.joined:
			bad("shared-"+ns.kind, "joins the %s namespace of container %s", ns.kind, other)
		}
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

// checkUser returns what is wrong with the user and supplementary groups of
// a container, or "". Only numeric IDs are accepted: a name is resolved in
// the image's passwd or group file, and a uid without a gid takes its
// primary group from the passwd file, root's unless the image says
// otherwise.
func checkUser(user string, groups []string) string {
	if user == "" {
		return "no user set: the image's default, root unless the image sets one"
	}
	uid, gid, hasGID := strings.Cut(user, ":")
	u, uok := numericID(uid)
	g, gok := numericID(gid)
	switch {
	case !hasGID || !uok || !gok:
		return fmt.Sprintf("%q is not a numeric uid:gid: names and a missing group are resolved in the image, to root's group unless it says otherwise", user)
	case u == 0:
		return fmt.Sprintf("runs as root (%s)", user)
	case g == 0:
		return fmt.Sprintf("primary group root (%s)", user)
	}
	for _, grp := range groups {
		switch n, ok := numericID(grp); {
		case !ok:
			return fmt.Sprintf("supplementary group %q is not a numeric gid (%v)", grp, groups)
		case n == 0:
			return fmt.Sprintf("supplementary group root (%v)", groups)
		}
	}
	return ""
}

// numericID parses a uid or gid as runc does (strconv.Atoi: "00" and "+0"
// are 0); a negative one is not an ID.
func numericID(s string) (int, bool) {
	n, err := strconv.Atoi(s)
	return n, err == nil && n >= 0
}

// isNoNewPrivileges matches the forms Docker accepts for the option.
func isNoNewPrivileges(opt string) bool {
	switch opt {
	case "no-new-privileges", "no-new-privileges:true", "no-new-privileges=true":
		return true
	}
	return false
}
