package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/api/chat/v1"
	"github.com/Thadopz/telltale/internal/diagnosis"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/runtime"
	"github.com/gogf/gf/v2/frame/g"
	"github.com/gogf/gf/v2/net/ghttp"
	"github.com/gogf/gf/v2/os/gcfg"
)

func TestConsolidationHTTPRolesAndReviews(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join("..", "..", "temp")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, "consolidation-http-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("SUPERBIZ_SQLITE_PATH", filepath.Join(dir, "http.db"))
	previous := g.Cfg().GetAdapter()
	t.Cleanup(func() { g.Cfg().SetAdapter(previous) })
	setRole := func(role string) {
		t.Helper()
		adapter, err := gcfg.NewAdapterContent(fmt.Sprintf(`{"identity":{"user_id":"configured-%s","roles":[%q]},"consolidation":{"mode":"shadow","min_new_incidents":2}}`, role, role))
		if err != nil {
			t.Fatal(err)
		}
		g.Cfg().SetAdapter(adapter)
	}
	setRole("viewer")
	rt, err := runtime.NewRuntime(ctx)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.DB().Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
		if err := runtime.CloseWithTimeout(rt); err != nil {
			t.Error(err)
		}
	})
	seedHTTPConsolidationHistory(t)
	s := ghttp.GetServer(t.Name())
	s.SetAddr("127.0.0.1:0")
	s.SetDumpRouterMap(false)
	bindRoutes(s, rt.Diagnostic, dir, rt.Consolidation)
	if err := s.Start(); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := s.Shutdown(); err != nil {
			t.Error(err)
		}
	})
	request := func(method, path, payload string, status int, responseData any) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(payload))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-User-Id", "header-admin")
		req.Header.Set("X-Roles", "admin")
		response := httptest.NewRecorder()
		s.ServeHTTP(response, req)
		if response.Code != status {
			t.Fatalf("%s %s: status = %d, want %d: %s", method, path, response.Code, status, response.Body)
		}
		var envelope struct {
			Message string          `json:"message"`
			Data    json.RawMessage `json:"data"`
		}
		if err := json.Unmarshal(response.Body.Bytes(), &envelope); err != nil || envelope.Message == "" || envelope.Data == nil {
			t.Fatalf("invalid response envelope: %s, %v", response.Body, err)
		}
		if responseData != nil {
			if err := json.Unmarshal(envelope.Data, responseData); err != nil {
				t.Fatalf("invalid response data: %s, %v", envelope.Data, err)
			}
		}
		return envelope.Message
	}
	base := "/api/consolidation"
	var list v1.ConsolidationListRes
	request(http.MethodGet, base+"/candidates", "", http.StatusOK, &list)
	if len(list.Items) != 0 {
		t.Fatalf("viewer saw unpublished results before any run: %+v", list)
	}
	if message := request(http.MethodPost, base+"/run", `{"force":true}`, http.StatusForbidden, nil); !strings.Contains(message, "permission denied") {
		t.Fatalf("viewer denial: %s", message)
	}
	setRole("oncall")
	var run v1.ConsolidationRunRes
	request(http.MethodPost, base+"/run", `{}`, http.StatusOK, &run)
	if run.Status != "succeeded" || run.CandidatesCreated != 2 {
		t.Fatalf("oncall run = %+v", run)
	}
	setRole("viewer")
	request(http.MethodGet, base+"/candidates?state=pending_review&kind=pattern&limit=1", "", http.StatusOK, &list)
	if len(list.Items) != 1 || list.Items[0].Kind != "pattern" || len(list.Items[0].SourceEvidenceIDs) != 2 {
		t.Fatalf("viewer filtered list: %+v", list)
	}
	pattern := list.Items[0].CandidateID
	request(http.MethodGet, base+"/candidates?kind=evidence_gap", "", http.StatusOK, &list)
	if len(list.Items) != 1 {
		t.Fatalf("gap candidates = %+v", list)
	}
	gap := list.Items[0].CandidateID
	approve := base + "/candidates/" + pattern + "/approve"
	reject := base + "/candidates/" + gap + "/reject"
	request(http.MethodPost, approve, "{}", http.StatusForbidden, nil)
	request(http.MethodPost, reject, "{}", http.StatusForbidden, nil)
	request(http.MethodGet, base+"/candidates?limit=101", "", http.StatusBadRequest, nil)
	setRole("oncall")
	var review v1.ConsolidationReviewRes
	request(http.MethodPost, approve, fmt.Sprintf(`{"note":"kept","reviewer":"spoofed","candidateId":%q}`, gap), http.StatusOK, &review)
	if review.Candidate.CandidateID != pattern || review.Candidate.State != "approved" || review.Candidate.ReviewedBy != "configured-oncall" || review.Candidate.ReviewNote != "kept" {
		t.Fatalf("approval = %+v", review)
	}
	setRole("admin")
	request(http.MethodPost, reject, `{"note":"needs evidence"}`, http.StatusOK, &review)
	if review.Candidate.CandidateID != gap || review.Candidate.State != "rejected" || review.Candidate.ReviewedBy != "configured-admin" {
		t.Fatalf("rejection = %+v", review)
	}
	request(http.MethodPost, base+"/candidates/"+gap+"/approve", "{}", http.StatusConflict, nil)
	request(http.MethodPost, base+"/candidates/"+strings.Repeat("f", 32)+"/reject", "{}", http.StatusNotFound, nil)
}

func seedHTTPConsolidationHistory(t *testing.T) {
	t.Helper()
	for n := 1; n <= 2; n++ {
		id := fmt.Sprintf("http-incident-%d", n)
		at := time.Now().UTC()
		evidenceID := fmt.Sprintf("ev-http-%d", n)
		matcher := evidence.DefaultClaimRuleRegistry()
		verified := matcher.MatchAt(evidence.CandidateClaim{ClaimID: "fact-" + id, ClaimType: evidence.ClaimLogError, EvidenceIDs: []string{evidenceID}}, []evidence.EvidenceItem{{
			EvidenceID: evidenceID, SourceKind: evidence.SourceRuntimeLog, RuntimeVerified: true, ObservedAt: at,
			Observations: []evidence.Observation{{Kind: evidence.ObservationLogError}},
		}}, nil, at)
		gap := matcher.MatchAt(evidence.CandidateClaim{ClaimID: "gap-" + id, ClaimType: evidence.ClaimLogError}, nil, nil, at)
		result, err := json.Marshal(diagnosis.DiagnoseResult{CoverageReports: []evidence.CoverageReport{verified, gap}})
		if err != nil {
			t.Fatal(err)
		}
		if _, err := g.DB().Exec(t.Context(), `INSERT INTO incidents(id, fingerprint, rule_id, domain, service, status, severity, first_seen_at, last_seen_at)
			VALUES (?, ?, 'errors', 'observability', 'catalog', 'resolved', 'warning', ?, ?)`, id, id, at, at); err != nil {
			t.Fatal(err)
		}
		if _, err := g.DB().Exec(t.Context(), `INSERT INTO incident_diagnosis_jobs(id, incident_id, episode_opened_at, request_json, status,
			next_attempt_at, conversation_id, result_json, completed_at) VALUES (?, ?, ?, '{}', 'succeeded', ?, ?, ?, ?)`, "job-"+id, id, at, at, id, string(result), at); err != nil {
			t.Fatal(err)
		}
	}
}
