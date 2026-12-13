package artifacts

import (
	"bytes"
	"encoding/json"
	"fmt"

	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/evidence/redaction"
	"github.com/Thadopz/telltale/internal/env/sandbox"
)

type Reference struct {
	ArtifactID   string `json:"artifact_id"`
	RelativePath string `json:"relative_path"`
	SizeBytes    int64  `json:"size_bytes"`
	Truncated    bool   `json:"truncated"`
}

// MaterializeObservation stores a redacted source payload before response
// budgeting, with the evidence ID issued for the same observation.
func MaterializeObservation(workspace *sandbox.Workspace, kind string, source evidence.Envelope, evidenceID string) (Reference, error) {
	data, err := json.Marshal(source.Data)
	if err != nil {
		return Reference{}, fmt.Errorf("encode sanitized observation payload: %w", err)
	}
	entry, err := workspace.Materialize(sandbox.Artifact{
		EvidenceID: evidenceID,
		Kind:       kind,
		Content:    bytes.NewReader(data),
		Truncated:  source.DataStatus == evidence.DataPartial || source.Evidence != nil && source.Evidence.ResultMetadata.Truncated,
	})
	if err != nil {
		return Reference{}, err
	}
	return Reference{
		ArtifactID:   entry.ArtifactID,
		RelativePath: entry.RelativePath,
		SizeBytes:    entry.SizeBytes,
		Truncated:    entry.Truncated,
	}, nil
}

func RedactObservationPayload(kind string, value any) (any, error) {
	raw, err := json.Marshal(value)
	if err != nil {
		return nil, fmt.Errorf("encode observation payload: %w", err)
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var payload any
	if err := decoder.Decode(&payload); err != nil {
		return nil, fmt.Errorf("decode observation payload for redaction: %w", err)
	}
	if kind == "query_internal_docs" {
		payload = redaction.RedactKnowledgePayload(payload)
	} else {
		payload = redaction.RedactToolPayload(payload)
	}
	return evidence.SanitizeUntrustedValue(payload), nil
}
