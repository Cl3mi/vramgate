package metrics

import (
	"bytes"
	"math"
	"slices"
	"strconv"
	"strings"
)

// Escaping of the text format: HELP text escapes backslash and newline,
// label values also the double quote.
var (
	helpEscaper  = strings.NewReplacer(`\`, `\\`, "\n", `\n`)
	labelEscaper = strings.NewReplacer(`\`, `\\`, "\n", `\n`, `"`, `\"`)
)

// formatValue writes a sample value as Prometheus parses it. Whole numbers
// below 1e15 (byte counts, counters) are written without an exponent.
func formatValue(v float64) string {
	switch {
	case math.IsInf(v, 1):
		return "+Inf"
	case math.IsInf(v, -1):
		return "-Inf"
	case math.IsNaN(v):
		return "NaN"
	case v == math.Trunc(v) && math.Abs(v) < 1e15:
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// sample writes one sample line: name{pairs} value, or name value without
// labels.
func sample(b *bytes.Buffer, name, pairs string, v float64) {
	b.WriteString(name)
	if pairs != "" {
		b.WriteByte('{')
		b.WriteString(pairs)
		b.WriteByte('}')
	}
	b.WriteByte(' ')
	b.WriteString(formatValue(v))
	b.WriteByte('\n')
}

// labelled is something kept per label set: the label values (for the
// order) and their formatted pairs.
type labelled struct {
	values []string
	pairs  string
}

// sorted returns the entries of m in the order of their label values.
func sorted[T any](m map[string]*T, key func(*T) []string) []*T {
	out := make([]*T, 0, len(m))
	for _, v := range m {
		out = append(out, v)
	}
	slices.SortFunc(out, func(a, b *T) int { return slices.Compare(key(a), key(b)) })
	return out
}
