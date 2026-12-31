// Package catalog loads and validates the model catalog: the declarative list
// of every model a vramgate node may run.
package catalog

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"os"
	"path"
	"regexp"
	"slices"
	"strconv"
	"strings"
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
	// ModalityDocument is whole-document OCR (/v1/ocr): a PDF or image in,
	// pages with text, tables and layout out.
	ModalityDocument Modality = "document"
)

// KnownRuntimes are the runtime adapters a catalog entry may reference.
var KnownRuntimes = []string{"llamacpp", "vllm", "tei", "speaches", "docling"}

// runtimeModalities lists what each runtime serves.
var runtimeModalities = map[string][]Modality{
	"llamacpp": {ModalityChat, ModalityOCR},
	"vllm":     {ModalityChat, ModalityOCR},
	"tei":      {ModalityEmbed, ModalityRerank},
	"speaches": {ModalityASR},
	"docling":  {ModalityDocument},
}

// imageRuntimes keep their weights in their image, pinned by its digest,
// instead of in the model store: Docling's come from several repositories
// (layout, tables, OCR), which a source of one repo cannot pin.
var imageRuntimes = []string{"docling"}

// doclingArg is the only kind of catalog arg docling takes: a tuning
// setting of docling-serve as an environment variable. Its security
// settings are not among them; the adapter fixes those.
var doclingArg = regexp.MustCompile(`^DOCLING_SERVE_(ENG_LOC_NUM_WORKERS|OCR_BATCH_SIZE|LAYOUT_BATCH_SIZE|TABLE_BATCH_SIZE|QUEUE_MAX_SIZE)=.+$`)

// standbyRuntimes can put a model to sleep (standby_mib).
var standbyRuntimes = []string{"vllm"}

const (
	defaultLoadTimeout    = 5 * time.Minute
	defaultRequestTimeout = 10 * time.Minute
	defaultMaxQueue       = 64
	// queueSlack is how much longer than its load a request may wait by
	// default: the wait includes queueing behind the load.
	queueSlack = time.Minute
)

// Catalog is the parsed catalog file.
type Catalog struct {
	Version int `yaml:"version"`
	// Aliases maps stable role names (e.g. "chat") to model ids. They are the
	// defaults; aliases changed by a swap are kept in the state file.
	Aliases map[string]string `yaml:"aliases"`
	// LockedAliases may not be swapped, and a swap kept in the state file
	// is ignored for them: their target changes only with the catalog. For
	// aliases whose model a client cannot change silently, such as an
	// embedding model behind a search index.
	LockedAliases []string `yaml:"locked_aliases"`
	// GPU is the GPU the catalog is written for; catalog check checks the
	// catalog against it. Optional.
	GPU    *GPU    `yaml:"gpu"`
	Models []Model `yaml:"models"`
}

// Locked reports whether alias is in locked_aliases.
func (c *Catalog) Locked(alias string) bool { return slices.Contains(c.LockedAliases, alias) }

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
	// MaxQueue bounds the requests waiting for the model to load.
	MaxQueue int `yaml:"max_queue"`
	// QueueTimeout bounds how long one request waits for the model,
	// including its load. Defaults to load_timeout plus one minute. Must be at least load_timeout.
	QueueTimeout time.Duration `yaml:"queue_timeout"`
	AllowPickle  bool          `yaml:"allow_pickle"`
	// StandbyMiB is the VRAM a sleeping model keeps (vLLM sleep mode). 0
	// means the model is unloaded instead of put to sleep.
	StandbyMiB int `yaml:"standby_mib"`
	// MemoryMiB caps the runtime container's RAM. 0 keeps the backend's
	// default (16 GiB). A vLLM model with standby_mib needs room for its
	// weights, which sleep mode copies to CPU memory.
	MemoryMiB int `yaml:"memory_mib"`
	// MaxInputTokens and MaxOutputTokens are what clients may send and ask
	// for (LiteLLM's model_info, which clients read from /model/info to
	// size their prompts). Together they must fit the runtime's context when the args
	// set it (--ctx-size, --max-model-len). 0 leaves a size unset.
	MaxInputTokens  int `yaml:"max_input_tokens"`
	MaxOutputTokens int `yaml:"max_output_tokens"`
	// Price is what LiteLLM charges a virtual key per request, in the
	// currency of the keys' max_budget. Unset fields cost nothing.
	Price Price `yaml:"price"`
	// Compute is the compute capabilities the image and the weights run
	// on: "7.5", "7.5-12.0" or "8.9+" (FP8 weights need 8.9). Optional.
	Compute string `yaml:"compute"`
}

// InImage reports whether the model's weights are in its runtime image
// rather than in the model store: nothing to pull or verify, and the
// image's digest is the model's revision.
func (m Model) InImage() bool { return slices.Contains(imageRuntimes, m.Runtime) }

// Revision is the pinned version of the model's weights: the source's
// commit, or for a model in its image the image's digest (sha256:<hex>).
func (m Model) Revision() string {
	if m.InImage() {
		if _, digest, ok := strings.Cut(m.Image, "@"); ok {
			return digest
		}
		return ""
	}
	return m.Source.Revision
}

// Price holds a model's prices. Which fields apply depends on the modality
// (priceFields); LiteLLM measures each.
type Price struct {
	// InputPerMTok is per million input tokens (chat, ocr, embed).
	InputPerMTok float64 `yaml:"input_per_mtok"`
	// OutputPerMTok is per million output tokens (chat, ocr).
	OutputPerMTok float64 `yaml:"output_per_mtok"`
	// PerQuery is per rerank request, whatever the number of documents.
	PerQuery float64 `yaml:"per_query"`
	// PerAudioSecond is per second of uploaded audio (asr).
	PerAudioSecond float64 `yaml:"per_audio_second"`
	// PerPage is per page of a document (document).
	PerPage float64 `yaml:"per_page"`
}

// priceFields lists the price fields that apply to each modality, in the
// order of Price.
var priceFields = map[Modality][]string{
	ModalityChat:     {"input_per_mtok", "output_per_mtok"},
	ModalityOCR:      {"input_per_mtok", "output_per_mtok"},
	ModalityEmbed:    {"input_per_mtok"},
	ModalityRerank:   {"per_query"},
	ModalityASR:      {"per_audio_second"},
	ModalityDocument: {"per_page"},
}

type priceField struct {
	name  string
	value float64
}

// fields returns the price's fields by their catalog names.
func (p Price) fields() []priceField {
	return []priceField{
		{"input_per_mtok", p.InputPerMTok}, {"output_per_mtok", p.OutputPerMTok},
		{"per_query", p.PerQuery}, {"per_audio_second", p.PerAudioSecond}, {"per_page", p.PerPage},
	}
}

// Source pins the model weights to a Hugging Face Hub commit. A model whose
// weights are in its image (InImage) has none.
type Source struct {
	Repo     string   `yaml:"repo"`
	Revision string   `yaml:"revision"`
	Include  []string `yaml:"include"`
}

// maxMemoryMiB bounds memory_mib (1 TiB).
const maxMemoryMiB = 1 << 20

var (
	idPattern       = regexp.MustCompile(`^[a-z0-9][a-z0-9._-]{0,62}$`)
	repoPattern     = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]*/[A-Za-z0-9][A-Za-z0-9._-]*$`)
	revisionPattern = regexp.MustCompile(`^[0-9a-f]{40}$`)
	digestPattern   = regexp.MustCompile(`^[^@\s]+@sha256:[0-9a-f]{64}$`)
)

// ValidID reports whether id is a valid model id or alias name.
func ValidID(id string) bool { return idPattern.MatchString(id) }

// ValidRevision reports whether rev is a pinned revision: a full commit SHA.
func ValidRevision(rev string) bool { return revisionPattern.MatchString(rev) }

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
		if m.QueueTimeout == 0 {
			m.QueueTimeout = m.LoadTimeout + queueSlack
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
		case ModalityChat, ModalityEmbed, ModalityRerank, ModalityASR, ModalityOCR, ModalityDocument:
		default:
			bad("unknown modality %q", m.Modality)
		}
		if !slices.Contains(KnownRuntimes, m.Runtime) {
			bad("unknown runtime %q (known: %v)", m.Runtime, KnownRuntimes)
		} else if mods := runtimeModalities[m.Runtime]; !slices.Contains(mods, m.Modality) {
			bad("runtime %s serves %v, not %q", m.Runtime, mods, m.Modality)
		}
		if m.Runtime == "llamacpp" && m.Modality == ModalityOCR {
			if n := countMMProj(m.Source.Include); n != 1 {
				bad("ocr on llamacpp needs exactly one mmproj*.gguf in source.include, got %d", n)
			}
		}
		if m.Runtime == "docling" {
			for _, a := range m.Args {
				if !doclingArg.MatchString(a) {
					bad("arg %q: docling takes only DOCLING_SERVE_<SETTING>=<value> for %s", a,
						"ENG_LOC_NUM_WORKERS, OCR_BATCH_SIZE, LAYOUT_BATCH_SIZE, TABLE_BATCH_SIZE, QUEUE_MAX_SIZE")
				}
			}
		}
		if m.Runtime == "speaches" && !slices.Contains(m.Source.Include, "README.md") {
			bad("speaches: source.include must contain README.md (speaches reads the model card)")
		}
		switch {
		case m.StandbyMiB == 0:
		case !slices.Contains(standbyRuntimes, m.Runtime):
			bad("standby_mib: runtime %s has no standby (only %v)", m.Runtime, standbyRuntimes)
		case m.StandbyMiB < 0:
			bad("standby_mib must be positive")
		case m.StandbyMiB >= m.VRAMEstimateMiB:
			bad("standby_mib (%d) must be less than vram_estimate_mib (%d)", m.StandbyMiB, m.VRAMEstimateMiB)
		}
		// A model with standby_mib but no memory_mib is allowed: the weights
		// may fit the default limit, and the catalog does not know their size.
		switch {
		case m.MemoryMiB == 0:
		case m.MemoryMiB < 0:
			bad("memory_mib must be positive")
		case m.MemoryMiB > maxMemoryMiB:
			bad("memory_mib (%d) must be at most %d", m.MemoryMiB, maxMemoryMiB)
		}
		switch {
		case m.MaxInputTokens < 0 || m.MaxOutputTokens < 0:
			bad("max_input_tokens and max_output_tokens must not be negative")
		case (m.Modality == ModalityASR || m.Modality == ModalityDocument) && m.MaxInputTokens > 0:
			bad("max_input_tokens does not apply to %q models", m.Modality)
		case m.MaxOutputTokens > 0 && m.Modality != ModalityChat && m.Modality != ModalityOCR:
			bad("max_output_tokens applies to chat and ocr models, not %q", m.Modality)
		}
		if ctx, flag := contextFlag(m.Args); ctx > 0 && m.MaxInputTokens+m.MaxOutputTokens > ctx {
			bad("max_input_tokens + max_output_tokens (%d) exceed the runtime's context of %d tokens (%s)", m.MaxInputTokens+m.MaxOutputTokens, ctx, flag)
		}
		for _, f := range m.Price.fields() {
			switch {
			case math.IsNaN(f.value) || math.IsInf(f.value, 0) || f.value < 0:
				bad("price.%s must be a finite number of at least 0", f.name)
			case f.value != 0 && !slices.Contains(priceFields[m.Modality], f.name):
				bad("price.%s does not apply to modality %q (it has %s)", f.name, m.Modality, strings.Join(priceFields[m.Modality], ", "))
			}
		}
		if !digestPattern.MatchString(m.Image) {
			bad("image must be pinned by digest (…@sha256:<64 hex>), got %q", m.Image)
		}
		switch {
		case m.InImage():
			if m.Source.Repo != "" || m.Source.Revision != "" || len(m.Source.Include) > 0 {
				bad("%s keeps its weights in its image; remove source", m.Runtime)
			}
		default:
			if !repoPattern.MatchString(m.Source.Repo) {
				bad("source.repo must be <owner>/<name>, got %q", m.Source.Repo)
			}
			if !revisionPattern.MatchString(m.Source.Revision) {
				bad("source.revision must be a 40-character commit SHA, got %q", m.Source.Revision)
			}
		}
		for _, p := range m.Source.Include {
			if _, err := path.Match(p, ""); err != nil {
				bad("invalid include pattern %q", p)
			}
		}
		if m.VRAMEstimateMiB <= 0 {
			bad("vram_estimate_mib must be positive")
		}
		if m.LoadTimeout <= 0 || m.RequestTimeout <= 0 || m.QueueTimeout <= 0 {
			bad("timeouts must be positive")
		}
		if m.QueueTimeout > 0 && m.QueueTimeout < m.LoadTimeout {
			bad("queue_timeout (%v) must be at least load_timeout (%v): requests would time out before a cold load finishes", m.QueueTimeout, m.LoadTimeout)
		}
		if m.MaxQueue <= 0 {
			bad("max_queue must be positive")
		}
		if m.Compute != "" {
			if _, err := ParseComputeRange(m.Compute); err != nil {
				bad("compute: %v", err)
			}
		}
	}
	if g := c.GPU; g != nil {
		if _, err := ParseComputeCap(g.Compute); err != nil {
			errs = append(errs, fmt.Errorf("gpu.compute: %w", err))
		}
		if g.VRAMMiB <= 0 {
			errs = append(errs, errors.New("gpu.vram_mib must be positive"))
		}
	}
	for _, alias := range slices.Sorted(maps.Keys(c.Aliases)) {
		target := c.Aliases[alias]
		switch {
		case !idPattern.MatchString(alias):
			errs = append(errs, fmt.Errorf("alias %q: invalid name", alias))
		case seen[alias]:
			errs = append(errs, fmt.Errorf("alias %q: shadows a model id", alias))
		case !seen[target]:
			errs = append(errs, fmt.Errorf("alias %q: unknown model %q", alias, target))
		}
	}
	for _, a := range c.LockedAliases {
		if _, ok := c.Aliases[a]; !ok {
			errs = append(errs, fmt.Errorf("locked_aliases: %q is not an alias", a))
		}
	}
	return errors.Join(errs...)
}

// contextFlags are the runtime flags that set the context length: llama.cpp's
// and vLLM's.
var contextFlags = []string{"--ctx-size", "-c", "--max-model-len"}

// contextFlag returns the context length the args set and the flag that set
// it (the last one wins, as for the runtimes), or 0.
func contextFlag(args []string) (int, string) {
	n, flag := 0, ""
	for i, a := range args {
		name, value, hasValue := strings.Cut(a, "=")
		if !slices.Contains(contextFlags, name) {
			continue
		}
		if !hasValue {
			if i+1 == len(args) {
				continue
			}
			value = args[i+1]
		}
		if v, err := strconv.Atoi(value); err == nil && v > 0 {
			n, flag = v, name
		}
	}
	return n, flag
}

// countMMProj counts the include entries that name a multimodal projector
// file (mmproj*.gguf, in any directory).
func countMMProj(include []string) int {
	n := 0
	for _, p := range include {
		if base := path.Base(p); strings.HasPrefix(base, "mmproj") && strings.HasSuffix(base, ".gguf") {
			n++
		}
	}
	return n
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
