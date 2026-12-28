// Command policy checks containers against the container policy of design
// §6.4 (decision 8 of the M6 plan) from the JSON of `docker inspect`, read
// from the files given or from stdin (one array or several in a row). A
// container complies when it
//
//   - runs as a numeric uid:gid, neither of them root (0, also written 00
//     or +0), with numeric supplementary groups other than root: a name,
//     or a uid without a gid, is resolved in the image, to root's group
//     unless the image says otherwise,
//   - has a read-only root filesystem,
//   - drops all capabilities (CapDrop ALL) and adds none,
//   - sets no-new-privileges,
//   - has a pids and a memory limit,
//   - is not privileged,
//   - shares none of the host's namespaces (network, PID, IPC, UTS,
//     user), except the orchestrator (compose service vramgate) its PID
//     namespace,
//   - joins no other container's namespace (container:<id>), except caddy
//     and litellm the network namespace of their mTLS sidecar,
//   - runs an image pinned by digest, or a local build by its image ID:
//     -local <ref>=<image id> (repeatable) names the build a container
//     created from <ref> must run.
//
// The compose file grants no capability, so there is no allowance for
// CapAdd. Every violation is printed; the exit status is 0 when all
// containers comply, 1 with violations and 2 for unusable input. The
// compose test runs it on every container of the stack and every runtime;
// the runtimes are not part of the compose project, they carry the label
// vramgate.instance of the orchestrator's --instance:
//
//	docker inspect $(docker ps -q --filter label=com.docker.compose.project=vramgate) \
//	  $(docker ps -q --filter label=vramgate.instance="${VRAMGATE_INSTANCE:-compose}") \
//	  | go run ./test/compose/policy -local "$VRAMGATE_IMAGE=$(docker image inspect -f '{{.Id}}' "$VRAMGATE_IMAGE")"
package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
)

func main() {
	os.Exit(run(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

// run is main with its inputs and outputs; it returns the exit status.
func run(args []string, stdin io.Reader, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("policy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	local := map[string]string{}
	fs.Func("local", "`ref=sha256:<id>`: a locally built image and the ID its containers must run (repeatable)", func(v string) error {
		return addLocal(local, v)
	})
	if err := fs.Parse(args); err != nil {
		return 2
	}
	cs, err := read(fs.Args(), stdin)
	if err != nil {
		fmt.Fprintln(stderr, "policy:", err)
		return 2
	}
	var vs []violation
	for _, c := range cs {
		vs = append(vs, check(c, local)...)
	}
	slices.SortStableFunc(vs, func(a, b violation) int { return strings.Compare(a.container, b.container) })
	for _, v := range vs {
		fmt.Fprintln(stdout, v)
	}
	if len(vs) > 0 {
		fmt.Fprintf(stdout, "%d violations in %d containers\n", len(vs), len(cs))
		return 1
	}
	fmt.Fprintf(stdout, "%d containers comply\n", len(cs))
	return 0
}

// addLocal parses one -local value into m.
func addLocal(m map[string]string, v string) error {
	ref, id, ok := strings.Cut(v, "=")
	if !ok || ref == "" || !imageID.MatchString(id) {
		return fmt.Errorf("want <ref>=sha256:<64 hex>, got %q", v)
	}
	m[ref] = id
	return nil
}

// read decodes the containers of every file (stdin without files); each
// holds one or more `docker inspect` arrays.
func read(files []string, stdin io.Reader) ([]container, error) {
	var cs []container
	decode := func(name string, r io.Reader) error {
		dec := json.NewDecoder(r)
		for {
			var batch []container
			err := dec.Decode(&batch)
			if errors.Is(err, io.EOF) {
				return nil
			}
			if err != nil {
				return fmt.Errorf("%s: want the JSON arrays of docker inspect: %w", name, err)
			}
			cs = append(cs, batch...)
		}
	}
	if len(files) == 0 {
		if err := decode("stdin", stdin); err != nil {
			return nil, err
		}
	}
	for _, f := range files {
		r, err := os.Open(f)
		if err != nil {
			return nil, err
		}
		err = decode(f, r)
		_ = r.Close()
		if err != nil {
			return nil, err
		}
	}
	if len(cs) == 0 {
		return nil, errors.New("no containers to check")
	}
	return cs, nil
}
