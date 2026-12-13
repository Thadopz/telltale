package eino

import (
	"slices"
	"strings"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/runner"
	"github.com/Thadopz/telltale/internal/runner/eino/trace"
)

func summarizeTrace(recorder *trace.Recorder) runner.TraceSummary {
	if recorder == nil {
		return runner.TraceSummary{}
	}
	items := recorder.ToolEvidence()
	summary := runner.TraceSummary{
		StepCount:     len(recorder.Steps()),
		ToolCalls:     make([]runner.ToolCallSummary, 0, len(items)),
		BudgetReports: make([]runner.BudgetSummary, 0),
	}
	for _, item := range items {
		if item.EvidenceID() != "" {
			summary.EvidenceCount++
		}
		if item.FailedQueryID() != "" || strings.EqualFold(item.Status(), "error") {
			summary.FailedToolCount++
		}
		sourceKind := evidence.EvidenceSourceKind("")
		resultMetadata := evidence.ResultMetadata{}
		if record, ok := item.Envelope.UsableEvidence(); ok {
			sourceKind = record.Provenance.SourceKind
			resultMetadata = record.ResultMetadata
		}
		summary.ToolCalls = append(summary.ToolCalls, runner.ToolCallSummary{
			ToolName:       item.ToolName,
			Status:         item.Status(),
			Summary:        item.Summary(),
			EvidenceID:     item.EvidenceID(),
			FailedQueryID:  item.FailedQueryID(),
			DataStatus:     item.Envelope.DataStatus,
			SourceKind:     sourceKind,
			ResultMetadata: resultMetadata,
		})
	}
	for _, step := range recorder.Steps() {
		if step.PromptTokens == 0 && step.EstimatedPromptTokens == 0 && step.FinalBudgetTokens == 0 {
			continue
		}
		summary.BudgetReports = append(summary.BudgetReports, runner.BudgetSummary{
			EstimatedPromptTokens: step.EstimatedPromptTokens,
			PromptTokens:          step.PromptTokens,
			CachedPromptTokens:    step.CachedPromptTokens,
			UncachedPromptTokens:  step.UncachedPromptTokens,
			CacheHitRatio:         step.CacheHitRatio,
			ProviderCacheEnabled:  step.ProviderCacheEnabled,
			ProviderCacheFallback: step.ProviderCacheFallback,
			CacheKeyFingerprint:   step.CacheKeyFingerprint,
			FinalBudgetTokens:     step.FinalBudgetTokens,
			ContextWindowTokens:   step.ContextWindowTokens,
			TrimmedLayers:         slices.Clone(step.TrimmedLayers),
		})
		summary.PromptTokens += step.PromptTokens
		summary.CachedPromptTokens += step.CachedPromptTokens
		summary.UncachedPromptTokens += step.UncachedPromptTokens
	}
	if summary.PromptTokens > 0 {
		summary.CacheHitRatio = float64(summary.CachedPromptTokens) / float64(summary.PromptTokens)
	}
	return summary
}
