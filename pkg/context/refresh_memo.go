package context

import (
	"fmt"
	"hash/fnv"
	"strings"
	"sync"

	"github.com/liuy/gbot/pkg/memory/long"
)

// RefreshInputs is the closed input set of a canonical prompt rebuild. The
// signature below decides whether a rebuild can be skipped; anything the
// build reads but the signature omits is a stale-by-skip bug waiting to
// happen. MemoryDir is the one deliberate exception: it is a closure
// constant (which dir the built spec points at), not a change signal, so it
// never enters the signature.
type RefreshInputs struct {
	WorkingDir   string
	ProjectDir   string
	SkillListing string
	MemoryDir    string
	Runtime      RuntimeInfoSnapshot
	Global       []ContextFile
	Project      []ContextFile
}

const (
	sigFieldSep  = "\x1f"
	sigRecordSep = "\x1e"
)

// Signature serializes the inputs in a fixed field order. The comparison is
// exact-value, not a digest: identical signatures must guarantee identical
// prompt bytes, and a hash would only make that probabilistic. The inputs
// are already in memory, so storing the full string costs nothing over a
// fixed-size digest.
func (in RefreshInputs) Signature() string {
	var b strings.Builder
	b.WriteString(in.WorkingDir)
	b.WriteString(sigFieldSep)
	b.WriteString(in.ProjectDir)
	b.WriteString(sigFieldSep)
	b.WriteString(in.SkillListing)
	b.WriteString(sigFieldSep)
	b.WriteString(in.Runtime.Host)
	b.WriteString(sigFieldSep)
	b.WriteString(in.Runtime.OS)
	b.WriteString(sigFieldSep)
	b.WriteString(in.Runtime.Shell)
	b.WriteString(sigFieldSep)
	b.WriteString(in.Runtime.GoVer)
	b.WriteString(sigFieldSep)
	b.WriteString(in.Runtime.RepoRoot)
	b.WriteString(sigFieldSep)
	for _, f := range in.Global {
		b.WriteString(f.Path)
		b.WriteString(sigRecordSep)
		b.WriteString(f.Content)
		b.WriteString(sigFieldSep)
	}
	for _, f := range in.Project {
		b.WriteString(f.Path)
		b.WriteString(sigRecordSep)
		b.WriteString(f.Content)
		b.WriteString(sigFieldSep)
	}
	return b.String()
}

// SignatureDigest is a fnv64a hex of Signature — display/debug only, never
// the memo key (see Signature for why).
func (in RefreshInputs) SignatureDigest() string {
	h := fnv.New64a()
	h.Write([]byte(in.Signature()))
	return fmt.Sprintf("%016x", h.Sum64())
}

// BuildSystemPromptSpecFromInputs builds the canonical spec from collected
// refresh inputs. No voice block — the caller decides, mirroring
// BuildSystemPromptSpec. MemoryDir is the override's only entry point:
// non-empty overrides, empty falls back to the workingDir-derived default,
// so the built spec's MemoryDir resolves the same dir the injected block
// re-reads at each cold moment.
func BuildSystemPromptSpecFromInputs(in RefreshInputs) *SystemPrompt {
	builder := NewBuilder(in.WorkingDir)
	builder.ProjectDir = in.ProjectDir
	builder.SkillListing = in.SkillListing
	builder.Runtime = &in.Runtime
	builder.MemoryDirOverride = in.MemoryDir
	return builder.BuildSpec()
}

// RefreshMemo gates a prompt rebuild on the input signature. The collect →
// compare → build sequence runs under one mutex so concurrent refreshes
// serialize — the second one sees the first's result instead of racing a
// duplicate build (omp runToolRegistryMutation's serialization intent).
type RefreshMemo struct {
	mu      sync.Mutex
	sig     string
	spec    *SystemPrompt
	userCtx map[string]string
	collect func() RefreshInputs
	build   func(RefreshInputs) (*SystemPrompt, map[string]string)
}

// NewRefreshMemo wires a memo around the collect/build pair. collect re-reads
// the inputs (disk); build turns them into the spec + user-context map.
func NewRefreshMemo(
	collect func() RefreshInputs,
	build func(RefreshInputs) (*SystemPrompt, map[string]string),
) *RefreshMemo {
	return &RefreshMemo{collect: collect, build: build}
}

// Refresh returns the memoized pair, rebuilding only when the input
// signature changed since the last build. A build that returned a nil spec
// is not memoized: nil means "no product", and re-running keeps that
// semantics observable per call.
func (m *RefreshMemo) Refresh() (*SystemPrompt, map[string]string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	in := m.collect()
	sig := in.Signature()
	if m.spec != nil && sig == m.sig {
		return m.spec, m.userCtx
	}
	spec, userCtx := m.build(in)
	m.sig = sig
	m.spec = spec
	m.userCtx = userCtx
	return spec, userCtx
}

// memoryDirFor is the Builder's spelling of override-or-default: the
// override when set, otherwise the workingDir-derived default. BuildSpec
// resolves it into the spec's MemoryDir so the transient injection reads the
// same dir the Builder would have.
func memoryDirFor(workingDir, memoryDirOverride string) string {
	if memoryDirOverride != "" {
		return memoryDirOverride
	}
	return long.GetMemoryPath(workingDir)
}
