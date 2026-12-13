package tools

import (
	"context"
	"encoding/json"
	"reflect"
	"strings"
	"testing"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/sandbox"
)

func TestProjectRawEvaluationOutputRemovesEvidenceMetadata(t *testing.T) {
	output := projectRawEvaluationOutput(`{"success":true,"status":"success","evidence_id":"ev_private","can_use_as_evidence":true,"data":{"value":7},"trust_level":"trusted","observations":[{"kind":"metric_value"}],"scope":{"fields":{"service":"card-service"}},"summary":"seven"}`)
	for _, forbidden := range []string{"evidence_id", "can_use_as_evidence", "trust_level", "observations", "scope"} {
		if strings.Contains(output, forbidden) {
			t.Fatalf("raw projection leaked %s: %s", forbidden, output)
		}
	}
	for _, expected := range []string{`"status":"success"`, `"value":7`, `"summary":"seven"`} {
		if !strings.Contains(output, expected) {
			t.Fatalf("raw projection lost %s: %s", expected, output)
		}
	}
}

func TestIssueToolOutputRejectsLegacyEnvelope(t *testing.T) {
	raw := `{"success":true,"status":"success","evidence_id":"external-id","can_use_as_evidence":true,"data_status":"present","data":{"message":"untrusted document"}}`
	output := IssueToolOutput(context.Background(), "query_internal_docs", raw)
	envelope := evidence.Parse(output).Envelope
	if envelope.Status != evidence.StatusProtocolError || envelope.Failure == nil {
		t.Fatalf("expected protocol gap, got %#v", envelope)
	}
	if envelope.DataStatus != evidence.DataUnknown || strings.TrimSpace(envelope.Failure.Reason) == "" {
		t.Fatalf("expected explicit protocol metadata, got %#v", envelope)
	}
}

func TestIssueToolOutputPreservesSQLResultMetadataAndReissuesEvidence(t *testing.T) {
	envelope := evidence.NewDataWithResultMetadata(
		map[string]any{"rows": []map[string]any{{"sql_digest": "select 1"}}},
		"bounded slow SQL",
		[]evidence.Observation{{
			Kind:   evidence.ObservationSlowSQL,
			Scope:  evidence.EvidenceScope{Fields: map[string]string{"sort_by": "avg_latency", "limit": "50"}},
			Fields: map[string]any{"sql_digest": "select 1"},
		}},
		evidence.ResultMetadata{
			ReturnedRows:     1,
			MaxRows:          50,
			ReturnedBytes:    128,
			MaxBytes:         64 * 1024,
			Truncated:        true,
			TruncationReason: "max_rows",
			SortBy:           "avg_latency",
		},
	)
	envelope.Evidence.EvidenceID = "external-id"
	output := IssueToolOutput(context.Background(), "mysql_slow_sql", evidence.Marshal(envelope))
	issued := evidence.Parse(output).Envelope
	record, ok := issued.UsableEvidence()
	if !ok || record.EvidenceID == "external-id" {
		t.Fatalf("expected a locally issued evidence id, got %#v", issued)
	}
	if issued.DataStatus != evidence.DataPartial || !record.ResultMetadata.Truncated || record.ResultMetadata.MaxRows != 50 {
		t.Fatalf("expected SQL result metadata to survive local issuance, got %#v", issued)
	}
	if !strings.Contains(output, "result_metadata") {
		t.Fatalf("expected serialized result metadata, got %s", output)
	}
}

func TestToolCaptureKeepsApprovedPayloadBeforeModelProjection(t *testing.T) {
	workspace, err := sandbox.Open("run-tool-capture", sandbox.Options{Root: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if err := workspace.Close(); err != nil {
			t.Error(err)
		}
	}()
	rows := make([]map[string]any, 80)
	for i := range rows {
		rows[i] = map[string]any{
			"sample":   i,
			"sql":      strings.Repeat("select public_column from read_only_snapshot where column is null ", 12),
			"password": "fixture-password",
		}
	}
	raw := evidence.Marshal(evidence.NewDataWithObservations(rows, "bounded slow SQL observations", []evidence.Observation{{
		Kind:   evidence.ObservationSlowSQL,
		Fields: map[string]any{"sql_digest": "select from read_only_snapshot"},
	}}))
	ctx := evidence.WithRunID(t.Context(), workspace.RunID())
	ordinary := evidence.Parse(IssueToolOutput(ctx, "db_slow_queries", raw)).Envelope
	captured := evidence.Parse(issueToolOutput(ctx, "db_slow_queries", raw, workspace)).Envelope
	record, ok := captured.UsableEvidence()
	if !ok || captured.DataStatus != ordinary.DataStatus || captured.Summary != ordinary.Summary ||
		!reflect.DeepEqual(captured.Data, ordinary.Data) || !reflect.DeepEqual(record.Observations, ordinary.Evidence.Observations) {
		t.Fatalf("tool capture changed model-facing output: %+v", captured)
	}
	entries := workspace.List().Artifacts
	if len(entries) != 1 || entries[0].EvidenceID != record.EvidenceID || entries[0].Truncated {
		t.Fatalf("artifact should refer to the issued evidence and preserve source coverage: %+v", entries)
	}
	data, err := workspace.Read(entries[0].RelativePath, entries[0].SizeBytes)
	if err != nil {
		t.Fatal(err)
	}
	var saved []map[string]any
	if err := json.Unmarshal(data, &saved); err != nil || len(saved) != len(rows) || strings.Contains(string(data), "fixture-password") {
		t.Fatalf("captured data lost rows or retained credentials: rows=%d err=%v", len(saved), err)
	}
}
