// Package metrics exposes Prometheus metrics in the text exposition format
// (version 0.0.4) without the client library: counters, histograms with
// fixed buckets, and gauges whose values are read at scrape time. The
// output is deterministic: families in name order, the series of a family
// in the order of their label values.
//
// Label values are written as given, so callers must keep their number
// bounded (catalog ids, status codes, never anything a client chooses).
package metrics

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
)

// ContentType is the media type of the text format. Prometheus 3 refuses a
// scrape whose Content-Type is missing or unknown.
const ContentType = "text/plain; version=0.0.4; charset=utf-8"

var (
	namePattern  = regexp.MustCompile(`^[a-zA-Z_:][a-zA-Z0-9_:]*$`)
	labelPattern = regexp.MustCompile(`^[a-zA-Z_][a-zA-Z0-9_]*$`)
)

// Registry holds metric families and writes them out. Registration panics
// on a programming error (an invalid or duplicate name); it is meant for
// startup.
type Registry struct {
	mu       sync.Mutex
	families []family        // in name order
	taken    map[string]bool // every sample name in use
}

// family is one metric family: a HELP and TYPE header and its samples.
type family interface {
	familyName() string
	write(b *bytes.Buffer)
}

// NewRegistry returns an empty registry.
func NewRegistry() *Registry {
	return &Registry{taken: map[string]bool{}}
}

// register adds f, whose samples use the names in samples.
func (r *Registry) register(f family, samples ...string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, s := range samples {
		if r.taken[s] {
			panic(fmt.Sprintf("metrics: %s registered twice", s))
		}
	}
	for _, s := range samples {
		r.taken[s] = true
	}
	i, _ := slices.BinarySearchFunc(r.families, f.familyName(), func(f family, name string) int {
		return strings.Compare(f.familyName(), name)
	})
	r.families = slices.Insert(r.families, i, f)
}

// WriteTo writes every family that has samples in the text format.
func (r *Registry) WriteTo(w io.Writer) (int64, error) {
	r.mu.Lock()
	fams := slices.Clone(r.families)
	r.mu.Unlock()
	var b bytes.Buffer
	for _, f := range fams {
		f.write(&b)
	}
	return b.WriteTo(w)
}

// Handler serves the registry in the text format.
func (r *Registry) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		var b bytes.Buffer
		_, _ = r.WriteTo(&b)
		w.Header().Set("Content-Type", ContentType)
		w.Header().Set("Content-Length", strconv.Itoa(b.Len()))
		_, _ = b.WriteTo(w)
	})
}

// desc is what every family has: its name, help text, type and label
// names.
type desc struct {
	name, help, typ string
	labels          []string
}

// newDesc validates the names of a family.
func newDesc(name, help, typ string, labels []string) desc {
	if !namePattern.MatchString(name) {
		panic(fmt.Sprintf("metrics: invalid metric name %q", name))
	}
	for i, l := range labels {
		if !labelPattern.MatchString(l) || strings.HasPrefix(l, "__") {
			panic(fmt.Sprintf("metrics: %s: invalid label name %q", name, l))
		}
		if slices.Contains(labels[:i], l) {
			panic(fmt.Sprintf("metrics: %s: label %q given twice", name, l))
		}
	}
	return desc{name: name, help: help, typ: typ, labels: slices.Clone(labels)}
}

func (d *desc) familyName() string { return d.name }

// header writes the HELP and TYPE lines.
func (d *desc) header(b *bytes.Buffer) {
	fmt.Fprintf(b, "# HELP %s %s\n# TYPE %s %s\n", d.name, helpEscaper.Replace(d.help), d.name, d.typ)
}

// pairs returns the label pairs of values (`a="x",b="y"`) for the label
// names of d, or false if the number of values is wrong.
func (d *desc) pairs(values []string) (string, bool) {
	if len(values) != len(d.labels) {
		return "", false
	}
	var b strings.Builder
	for i, v := range values {
		if i > 0 {
			b.WriteByte(',')
		}
		b.WriteString(d.labels[i])
		b.WriteString(`="`)
		b.WriteString(labelEscaper.Replace(v))
		b.WriteByte('"')
	}
	return b.String(), true
}

// mustPairs is pairs for a caller that passed the wrong number of label
// values: a programming error.
func (d *desc) mustPairs(values []string) string {
	p, ok := d.pairs(values)
	if !ok {
		panic(fmt.Sprintf("metrics: %s takes %d label values (%v), got %d", d.name, len(d.labels), d.labels, len(values)))
	}
	return p
}
