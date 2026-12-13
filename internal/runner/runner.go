package runner

import (
	"context"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
)

// DiagnoseRunner executes a prepared read-only diagnosis. Runners must enforce
// tool authorization using the principal in ctx and honor trusted incident
// scope. The caller owns identity, validation and conversation persistence.
type DiagnoseRunner interface {
	Run(context.Context, Request) (Result, error)
	// Stream emits progress and draft events. The caller emits terminal events
	// after persisting the completed turn. A nil sink discards events.
	Stream(context.Context, Request, EventSink) (Result, error)
}

type Request struct {
	Question              string
	UserID                string
	ConversationID        string
	StorageConversationID string
	SessionState          string
	DurableMemory         string
	ToolResults           string
	Incident              *Incident
}

// Incident carries trusted scope from the watcher.
type Incident struct {
	Domain         string
	Service        string
	Start          time.Time
	End            time.Time
	DatabaseProbe  bool
	DatabaseTarget string
}

type Result struct {
	Answer          string
	DraftAnswer     string // Last draft delivered to a streaming caller.
	ClaimSet        evidence.ClaimSet
	CoverageReports []evidence.CoverageReport
	Hypotheses      []Hypothesis
	// RetainedHypotheses are the hypotheses eligible for conversation memory.
	RetainedHypotheses []Hypothesis
	DiagnosticSnapshot string
	EvidenceIDs        []string
	FailedQueryIDs     []string
	TraceSummary       TraceSummary
}

// StreamEvent contains a display-ready payload and safe, bounded trace data.
type StreamEvent struct {
	Name string
	Data string
}

type EventSink func(StreamEvent) error

type TraceSummary struct {
	StepCount            int               `json:"step_count"`
	EvidenceCount        int               `json:"evidence_count"`
	FailedToolCount      int               `json:"failed_tool_count"`
	ToolCalls            []ToolCallSummary `json:"tool_calls,omitempty"`
	BudgetReports        []BudgetSummary   `json:"budget_reports,omitempty"`
	PromptTokens         int               `json:"prompt_tokens,omitempty"`
	CachedPromptTokens   int               `json:"cached_prompt_tokens,omitempty"`
	UncachedPromptTokens int               `json:"uncached_prompt_tokens,omitempty"`
	CacheHitRatio        float64           `json:"cache_hit_ratio,omitempty"`
}

type ToolCallSummary struct {
	ToolName       string                      `json:"tool_name"`
	Status         string                      `json:"status"`
	Summary        string                      `json:"summary,omitempty"`
	EvidenceID     string                      `json:"evidence_id,omitempty"`
	FailedQueryID  string                      `json:"failed_query_id,omitempty"`
	DataStatus     string                      `json:"data_status,omitempty"`
	SourceKind     evidence.EvidenceSourceKind `json:"source_kind,omitempty"`
	ResultMetadata evidence.ResultMetadata     `json:"result_metadata,omitempty"`
}

type BudgetSummary struct {
	EstimatedPromptTokens int      `json:"estimated_prompt_tokens,omitempty"`
	PromptTokens          int      `json:"prompt_tokens,omitempty"`
	CachedPromptTokens    int      `json:"cached_prompt_tokens,omitempty"`
	UncachedPromptTokens  int      `json:"uncached_prompt_tokens,omitempty"`
	CacheHitRatio         float64  `json:"cache_hit_ratio,omitempty"`
	ProviderCacheEnabled  bool     `json:"provider_cache_enabled,omitempty"`
	ProviderCacheFallback bool     `json:"provider_cache_fallback,omitempty"`
	CacheKeyFingerprint   string   `json:"cache_key_fingerprint,omitempty"`
	FinalBudgetTokens     int      `json:"final_budget_tokens,omitempty"`
	ContextWindowTokens   int      `json:"context_window_tokens,omitempty"`
	TrimmedLayers         []string `json:"trimmed_layers,omitempty"`
}

type HypothesisStatus string

// DiagnosticCheck describes a bounded tool check for a hypothesis.
type DiagnosticCheck struct {
	ID                       string         `json:"id"`
	ToolName                 string         `json:"tool_name"`
	Arguments                map[string]any `json:"arguments,omitempty"`
	ExpectedObservationKinds []string       `json:"expected_observation_kinds,omitempty"`
}

type Hypothesis struct {
	Service              string
	Start                string
	End                  string
	Reason               string
	OpposingEvidenceIDs  []string
	RetainedFacts        []Fact
	ID                   string
	Type                 string
	Statement            string
	Checks               []DiagnosticCheck
	DiscriminatingChecks []string
	Status               HypothesisStatus
	EvidenceIDs          []string
	LogReferences        []string
	CoverageGaps         []string
	CompletedLogChecks   []string
	LogWindows           []string
}

type Fact struct {
	EvidenceID string  `json:"evidence_id"`
	Tool       string  `json:"tool"`
	Service    string  `json:"service"`
	Metric     string  `json:"metric"`
	Start      string  `json:"start"`
	End        string  `json:"end"`
	Before     float64 `json:"before"`
	After      float64 `json:"after"`
}
