package verifier

import (
	"slices"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/env/evidence"
)

var checkTime = time.Date(2026, 6, 1, 12, 0, 0, 0, time.UTC)

func issuedObservation(t *testing.T, observation evidence.Observation, metadata evidence.ResultMetadata) evidence.EvidenceItem {
	t.Helper()
	envelope := evidence.NewDataWithResultMetadata(nil, "observation", []evidence.Observation{observation}, metadata)
	envelope.Evidence.Attestation.ObservedAt = checkTime
	issued, err := IssueEnvelope(envelope, evidence.IssueMetadata{
		Issuer:       "env:test",
		RunID:        "run-observation",
		ExpiresAfter: time.Minute,
	})
	if err != nil {
		t.Fatal(err)
	}
	item, ok := issued.ToEvidenceItem("observation")
	if !ok || item.EvidenceID == envelope.Evidence.EvidenceID || item.ContentDigest == "" {
		t.Fatalf("evidence was not issued with a fresh identity: %+v", item)
	}
	return item
}

func claimFor(kind string, assertion string, item evidence.EvidenceItem) evidence.ClaimSet {
	return evidence.ClaimSet{
		SchemaVersion: evidence.ClaimSchemaVersion,
		Claims: []evidence.CandidateClaim{{
			ClaimID:       " finding ",
			ClaimType:     kind,
			AssertionKind: assertion,
			Subject:       evidence.SubjectRef{Service: "orders"},
			EvidenceIDs:   []string{item.EvidenceID, item.EvidenceID},
		}},
	}
}

func TestVerifySubmissionCoverageAndTruncation(t *testing.T) {
	cases := []struct {
		name         string
		observedKind string
		claimType    string
		assertion    string
		metadata     evidence.ResultMetadata
		status       string
		wantGap      bool
	}{
		{
			name: "matching runtime fact", observedKind: evidence.ObservationLogError,
			claimType: evidence.ClaimLogError, assertion: evidence.AssertionFact, status: evidence.CoverageCovered,
		},
		{
			name: "wrong observation kind", observedKind: evidence.ObservationMetricValue,
			claimType: evidence.ClaimLogError, assertion: evidence.AssertionFact, status: evidence.CoveragePartial, wantGap: true,
		},
		{
			name: "matching static assertion", observedKind: evidence.ObservationStaticCodeDeclaration,
			claimType: evidence.ClaimImplementationContains, assertion: evidence.AssertionImplementation, status: evidence.CoverageStaticallySupported,
		},
		{
			name: "static evidence cannot prove a runtime fact", observedKind: evidence.ObservationStaticCodeDeclaration,
			claimType: evidence.ClaimLogError, assertion: evidence.AssertionFact, status: evidence.CoveragePartial, wantGap: true,
		},
		{
			name: "partial distribution cannot prove aggregate", observedKind: evidence.ObservationStatusDistribution,
			claimType: evidence.ClaimStatusDistribution, assertion: evidence.AssertionFact,
			metadata: evidence.ResultMetadata{Truncated: true, ReturnedRows: 10, MaxRows: 10}, status: evidence.CoveragePartial, wantGap: true,
		},
		{
			name: "intact log observation can support a bounded fact", observedKind: evidence.ObservationLogError,
			claimType: evidence.ClaimLogError, assertion: evidence.AssertionFact,
			metadata: evidence.ResultMetadata{Truncated: true}, status: evidence.CoverageCovered,
		},
	}
	for _, test := range cases {
		t.Run(test.name, func(t *testing.T) {
			item := issuedObservation(t, evidence.Observation{
				Kind:    test.observedKind,
				Subject: evidence.SubjectRef{Service: "orders"},
			}, test.metadata)
			result := VerifySubmission([]evidence.EvidenceItem{item}, nil, claimFor(test.claimType, test.assertion, item), checkTime)
			if result.Accepted == test.wantGap || len(result.CoverageReports) != 1 || result.CoverageReports[0].Status != test.status {
				t.Fatalf("unexpected verification: %+v", result)
			}
			if result.ClaimSet.Claims[0].ClaimID != "finding" || len(result.ClaimSet.Claims[0].EvidenceIDs) != 1 {
				t.Fatalf("claim was not normalized: %+v", result.ClaimSet)
			}
			if test.wantGap && !hasGap(result, UncoveredClaim, "", "") {
				t.Fatalf("missing uncovered claim gap: %+v", result.Gaps)
			}
		})
	}
}

func TestVerifySubmissionRejectsConflictsTamperingAndExpiredEvidence(t *testing.T) {
	observation := evidence.Observation{
		Kind:    evidence.ObservationLogError,
		Subject: evidence.SubjectRef{Service: "orders"},
		Fields:  map[string]any{"error_code": "ORD_TIMEOUT"},
	}
	first := issuedObservation(t, observation, evidence.ResultMetadata{})
	claimSet := claimFor(evidence.ClaimLogError, evidence.AssertionFact, first)
	observation.Fields = map[string]any{"error_code": "ORD_CANCELLED"}
	second := issuedObservation(t, observation, evidence.ResultMetadata{})
	second.EvidenceID = first.EvidenceID
	conflict := VerifySubmission([]evidence.EvidenceItem{first, second}, nil, claimSet, checkTime)
	if conflict.Accepted || len(conflict.Conflicts) != 1 || !hasGap(conflict, ConflictingID, first.EvidenceID, "") ||
		conflict.CoverageReports[0].Status != evidence.CoverageConflict || len(conflict.CoverageReports[0].MatchedEvidenceIDs) != 0 {
		t.Fatalf("conflicting evidence supported an assertion: %+v", conflict)
	}

	tampered := second
	tampered.ResultMetadata.Truncated = true
	invalid := VerifySubmission([]evidence.EvidenceItem{tampered}, nil, claimSet, checkTime)
	if invalid.Accepted || !hasGap(invalid, InvalidEvidence, first.EvidenceID, "") {
		t.Fatalf("tampered observations were accepted: %+v", invalid)
	}

	atExpiry := VerifySubmission([]evidence.EvidenceItem{first}, nil, claimSet, checkTime.Add(time.Minute))
	if atExpiry.Accepted || !hasGap(atExpiry, ExpiredEvidence, first.EvidenceID, "") {
		t.Fatalf("evidence was accepted at its expiry boundary: %+v", atExpiry)
	}
}

func TestLogClaimCannotCrossTenantWithinSameService(t *testing.T) {
	scope := func(tenant string) evidence.EvidenceScope {
		return evidence.EvidenceScope{Fields: map[string]string{
			"tenant":      tenant,
			"environment": "production",
		}}
	}
	item := issuedObservation(t, evidence.Observation{
		Kind:    evidence.ObservationLogError,
		Subject: evidence.SubjectRef{Service: "orders"},
		Scope:   scope("tenant-a"),
	}, evidence.ResultMetadata{})
	for tenant, want := range map[string]bool{"tenant-a": true, "tenant-b": false} {
		claims := claimFor(evidence.ClaimLogError, evidence.AssertionFact, item)
		claims.Claims[0].Scope = scope(tenant)
		result := VerifySubmission([]evidence.EvidenceItem{item}, nil, claims, checkTime)
		if result.Accepted != want {
			t.Fatalf("tenant %q: %+v", tenant, result)
		}
	}
}

func TestVerifySubmissionKeepsEachObservationInItsOwnScope(t *testing.T) {
	scope := evidence.EvidenceScope{Fields: map[string]string{"environment": "production"}}
	subject := evidence.SubjectRef{Service: "orders"}
	envelope := evidence.NewDataWithObservations(nil, "scoped logs", []evidence.Observation{
		{
			Kind:    evidence.ObservationLogError,
			Subject: subject,
			Scope:   evidence.EvidenceScope{Fields: map[string]string{"environment": "staging"}},
		},
		{
			Kind:    evidence.ObservationLogError,
			Subject: evidence.SubjectRef{Service: "payments"},
			Scope:   scope,
		},
	})
	issued, err := IssueEnvelope(envelope, evidence.IssueMetadata{Issuer: "env:logs"})
	if err != nil {
		t.Fatal(err)
	}
	item, ok := issued.ToEvidenceItem("logs")
	if !ok {
		t.Fatal("issued logs are missing")
	}
	claims := claimFor(evidence.ClaimLogError, evidence.AssertionFact, item)
	claims.Claims[0].Scope = scope
	result := VerifySubmission([]evidence.EvidenceItem{item}, nil, claims, checkTime)
	if result.Accepted || result.CoverageReports[0].Status != evidence.CoverageUncovered {
		t.Fatalf("different observations were combined to invent a scoped log: %+v", result)
	}
}

func TestIssueEnvelopeBindsPartialStatusToTruncationMetadata(t *testing.T) {
	envelope := evidence.NewDataWithObservations("sample", "partial distribution", []evidence.Observation{{
		Kind:    evidence.ObservationStatusDistribution,
		Subject: evidence.SubjectRef{Service: "orders"},
	}})
	completeStatus := envelope.DataStatus
	envelope.DataStatus = evidence.DataPartial
	issued, err := IssueEnvelope(envelope, evidence.IssueMetadata{Issuer: "env:metrics"})
	if err != nil {
		t.Fatal(err)
	}
	item, ok := issued.ToEvidenceItem("metrics")
	if !ok || !item.ResultMetadata.Truncated {
		t.Fatalf("partial result did not sign its truncation metadata: %+v", item)
	}
	result := VerifySubmission([]evidence.EvidenceItem{item}, nil, claimFor(evidence.ClaimStatusDistribution, evidence.AssertionFact, item), checkTime)
	if result.Accepted || result.CoverageReports[0].Status != evidence.CoveragePartial {
		t.Fatalf("partial evidence proved a complete distribution: %+v", result)
	}
	issued.DataStatus = completeStatus
	if err := VerifyEnvelope(issued); err == nil {
		t.Fatal("altered partial status was accepted")
	}
}

func TestVerifySubmissionTracksOmittedFailures(t *testing.T) {
	failure := evidence.NewFailure(evidence.StatusTimeout, "TIMEOUT", "deadline", "log query timed out")
	query, ok := failure.ToFailedQuery("logs")
	if !ok {
		t.Fatal("timeout was not captured as a failed query")
	}
	claims := evidence.ClaimSet{SchemaVersion: evidence.ClaimSchemaVersion}
	result := VerifySubmission(nil, []evidence.FailedQuery{query}, claims, checkTime)
	if result.Accepted || !hasGap(result, OmittedFailure, "", query.FailedQueryID) {
		t.Fatalf("omitted timeout was accepted: %+v", result)
	}
	claims.Claims = []evidence.CandidateClaim{{
		ClaimID:        "logs",
		ClaimType:      evidence.ClaimLogError,
		AssertionKind:  evidence.AssertionHypothesis,
		FailedQueryIDs: []string{query.FailedQueryID},
	}}
	result = VerifySubmission(nil, []evidence.FailedQuery{query}, claims, checkTime)
	if !result.Accepted || result.CoverageReports[0].Status != evidence.CoverageUnknown {
		t.Fatalf("acknowledged timeout did not remain unknown: %+v", result)
	}
	claims.Claims[0].AssertionKind = evidence.AssertionFact
	result = VerifySubmission(nil, []evidence.FailedQuery{query}, claims, checkTime)
	if result.Accepted || !hasGap(result, UncoveredClaim, "", "") {
		t.Fatalf("timeout was accepted as a fact: %+v", result)
	}
	claims.Claims[0].AssertionKind = "unsupported"
	result = VerifySubmission(nil, []evidence.FailedQuery{query}, claims, checkTime)
	if result.Accepted || result.ClaimError == nil || !hasGap(result, InvalidClaimSet, "", "") {
		t.Fatalf("invalid claim schema passed verification: %+v", result)
	}
}

func hasGap(result VerificationResult, code GapCode, evidenceID string, failureID string) bool {
	return slices.ContainsFunc(result.Gaps, func(gap Gap) bool {
		return gap.Code == code && gap.EvidenceID == evidenceID && gap.FailedQueryID == failureID
	})
}
