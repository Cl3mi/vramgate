// Package catalog loads and validates the model catalog: the declarative list
// of every model a vramgate node may run.
package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"regexp"
	"slices"
	"time"

	"gopkg.in/yaml.v3"
)

// Modality is the kind of API a model serves.
type Modality string

const (
	ModalityChat   Modality = "chat"
	ModalityEmbed  Modality = "embed"
	ModalityRerank Modality = "rerank"
	ModalityASR    Modality = "asr"
	ModalityOCR    Modality = "ocr"
)

// KnownRuntimes are the runtime adapters a catalog entry may reference.
var KnownRuntimes = []string{"llamacpp", "vllm", "tei", "speaches"}

const (
	defaultLoadTimeout    = 5 * time.Minute
	defaultRequestTimeout = 10 * time.Minute
	defaultMaxQueue       = 64
)

// Catalog is the parsed catalog file.
type Catalog struct {
	Version int     `yaml:"version"`
	Models  []Model `yaml:"models"`
}

// Model is one catalog entry.
type Model struct {
	ID              string        `yaml:"id"`
	Modality        Modality      `yaml:"modality"`
	Runtime         string        `yaml:"runtime"`
	Image           string        `yaml:"image"`
	Source          Source        `yaml:"source"`
	VRAMEstimateMiB int           `yaml:"vram_estimate_mib"`
	Args            []string      `yaml:"args"`
	LoadTimeout     time.Duration `yaml:"load_timeout"`
	RequestTimeout  time.Duration `yaml:"request_timeout"`
	// MaxQueue is parsed and validated; enforced by the M2 scheduler.
	MaxQueue    int  `yaml:"max_queue"`
	AllowPickle bool `yaml:"allow_pickle"`
}

// Source pins the model weights to a Hugging Face Hub commit.
type Source struct {
	Repo     string   `yaml:"repo"`
	Revision string   `yaml:"revision"`
	Include  []string `yaml:"include"`
}

var (
	idPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	repoPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern   = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
)

// Load reads and validates the catalog file at path.
func Load(path string) (*Catalog, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read catalog: %w", err)
	}
	return Parse(data)
}

// Parse decodes a catalog, rejecting unknown fields, applies defaults and
// validates the result.
func Parse(data []byte) (*Catalog, error) {
	dec := yaml.NewDecoder(bytes.NewReader(data))
	dec.KnownFields(true)
	var c Catalog
	if err := dec.Decode(&c); err != nil {
		if errors.Is(err, io.EOF) {
			return nil, errors.New("parse catalog: catalog is empty")
		}
		return nil, fmt.Errorf("parse catalog: %w", err)
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("parse catalog: multiple YAML documents")
	}
	c.applyDefaults()
	if err := c.Validate(); err != nil {
		return nil, err
	}
	return &c, nil
}

func (c *Catalog) applyDefaults() {
	for i := range c.Models {
		m := &c.Models[i]
		if m.LoadTimeout == 0 {
			m.LoadTimeout = defaultLoadTimeout
		}
		if m.RequestTimeout == 0 {
			m.RequestTimeout = defaultRequestTimeout
		}
		if m.MaxQueue == 0 {
			m.MaxQueue = defaultMaxQueue
		}
	}
}

// Validate reports every problem in the catalog at once.
func (c *Catalog) Validate() error {
	var errs []error
	if c.Version != 1 {
		errs = append(errs, fmt.Errorf("unsupported catalog version %d (want 1)", c.Version))
	}
	seen := make(map[string]bool, len(c.Models))
	for i, m := range c.Models {
		bad := func(format string, args ...any) {
			errs = append(errs, fmt.Errorf("models[%d] (%s): %s", i, m.ID, fmt.Sprintf(format, args...)))
		}
		if !idPattern.MatchString(m.ID) {
			bad("invalid id (want lower-case letters, digits, '.', '_', '-')")
		}
		if seen[m.ID] {
			bad("duplicate id")
		}
		seen[m.ID] = true
		switch m.Modality {
		case ModalityChat, ModalityEmbed, ModalityRerank, ModalityASR, ModalityOCR:
		default:
			bad("unknown modality %q", m.Modality)
		}
		if !slices.Contains(KnownRuntimes, m.Runtime) {
			bad("unknown runtime %q (known: %v)", m.Runtime, KnownRuntimes)
		}
		if !digestPattern.MatchString(m.Image) {
			bad("image must be pinned by digest (…@sha256:<64 hex>), got %q", m.Image)
		}
		if !repoPattern.MatchString(m.Source.Repo) {
			bad("source.repo must be <owner>/<name>, got %q", m.Source.Repo)
		}
		if !revisionPattern.MatchString(m.Source.Revision) {
			bad("source.revision must be a 40-character commit SHA, got %q", m.Source.Revision)
		}
		for _, p := range m.Source.Include {
			if _, err := path.Match(p, ""); err != nil {
				bad("invalid include pattern %q", p)
			}
		}
		if m.VRAMEstimateMiB <= 0 {
			bad("vram_estimate_mib must be positive")
		}
		if m.LoadTimeout <= 0 || m.RequestTimeout <= 0 {
			bad("timeouts must be positive")
		}
		if m.MaxQueue <= 0 {
			bad("max_queue must be positive")
		}
	}
	return errors.Join(errs...)
}

// Get returns the model with the given id.
func (c *Catalog) Get(id string) (Model, bool) {
	for _, m := range c.Models {
		if m.ID == id {
			return m, true
		}
	}
	return Model{}, false
}
