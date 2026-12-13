package env

import (
	"encoding/json"
	"math"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/verifier"
)

func inspectionSession(t *testing.T) (*Session, WindowRequest) {
	t.Helper()
	root := configureTestSandbox(t)
	files := map[string]string{
		"manifest.json": `{"cases":{"demo":{"services":["web","worker"],"metrics_file":"metrics.csv","logs_file":"logs.csv","traces_file":"traces.csv"}}}`,
		"metrics.csv": `time,web_load,worker_private
2026-01-01T00:00:00Z,1,10
2026-01-01T00:01:00Z,3,10
2026-01-01T00:02:00Z,4,11
2026-01-01T00:03:00Z,6,11`,
		"logs.csv": `timestamp,service,message
2026-01-01T00:00:01Z,web,ok
2026-01-01T00:02:01Z,web,timeout on request
2026-01-01T00:02:02Z,worker,error`,
		"traces.csv": `traceID,spanID,parentSpanID,serviceName,operationName,startTime,duration_ms,statusCode
a,b,,web,get,2026-01-01T00:00:01Z,4,ok
c,d,,web,get,2026-01-01T00:02:04Z,10,error`,
	}
	for name, data := range files {
		if err := os.WriteFile(filepath.Join(root, name), []byte(data), 0600); err != nil {
			t.Fatal(err)
		}
	}
	service := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"online": {
			Kind: telemetry.KindTempo, URL: "http://localhost",
			Tenant: "tenant", Environment: "eval",
			Services: map[string]authz.Permission{"web": authz.PermMetricsRead},
		},
		"protected": {
			Kind: telemetry.KindReplay, RootDir: root,
			ManifestPath: filepath.Join(root, "manifest.json"),
			Tenant:       "tenant", Environment: "eval", Permission: authz.PermLogsRead,
			Services: map[string]authz.Permission{"web": authz.PermMetricsRead},
		},
		"offline": {
			Kind: telemetry.KindReplay, RootDir: root,
			ManifestPath: filepath.Join(root, "manifest.json"),
			Tenant:       "tenant", Environment: "eval",
			Services: map[string]authz.Permission{"web": authz.PermMetricsRead},
		},
	}))
	ctx := authz.WithPrincipal(t.Context(), authz.Principal{
		UserID: "operator", TenantID: "tenant", Roles: []string{"oncall"},
	})
	session, err := NewSession(ctx, "test", Backends{Telemetry: service})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := session.Close(); err != nil {
			t.Error(err)
		}
	})
	return session, WindowRequest{
		Source: "offline", Service: "web", Environment: "eval", CaseID: "demo",
		Start: "2026-01-01T00:02:00Z", End: "2026-01-01T00:03:00Z",
	}
}

func TestInspectAndCompareReplay(t *testing.T) {
	s, req := inspectionSession(t)
	result, err := s.InspectService(req, DelegateRead)
	if err != nil || result.Status != evidence.StatusSuccess || result.Evidence.ResultMetadata.ReturnedRows != 1 {
		t.Fatalf("discovery: %+v %v", result, err)
	}
	if result.Evidence.Provenance.SourceKind != "replay" || result.Evidence.Provenance.RuntimeVerified {
		t.Fatalf("invalid replay provenance: %+v", result.Evidence.Provenance)
	}
	var decoded evidence.Envelope
	decoder := json.NewDecoder(strings.NewReader(evidence.Marshal(result)))
	decoder.UseNumber()
	if err := decoder.Decode(&decoded); err != nil {
		t.Fatal(err)
	}
	if err := verifier.VerifyEnvelope(decoded); err != nil {
		t.Fatal(err)
	}
	if data := evidence.Marshal(decoded); !strings.Contains(data, `"p50":4`) || !strings.Contains(data, `"p95":6`) {
		t.Fatalf("missing signed inspection percentiles: %s", data)
	}
	req.BaselineStart, req.BaselineEnd = "2026-01-01T00:00:00Z", "2026-01-01T00:01:00Z"
	req.Metrics = []string{"load", "missing"}
	req.LogSource, req.TraceSource = req.Source, req.Source
	result, err = s.CompareWindows(req, DelegateRead, MaterializePayload)
	ref, ok := result.Data.(ArtifactReference)
	if err != nil || !ok || result.DataStatus != evidence.DataPartial || result.Evidence.Attestation.RunID == "" {
		t.Fatalf("comparison: %+v %v", result, err)
	}
	data, err := s.ReadArtifact(ref.RelativePath, ref.SizeBytes)
	if err != nil {
		t.Fatal(err)
	}
	var report struct {
		Signals []windowComparison `json:"signals"`
	}
	if err := json.Unmarshal(data, &report); err != nil {
		t.Fatal(err)
	}
	rows := report.Signals
	if len(rows) != 4 || rows[0].Current.Samples != 2 || rows[0].Delta == nil || *rows[0].Delta != 3 ||
		rows[0].Current.P50 == nil || *rows[0].Current.P50 != 4 || rows[0].Current.P95 == nil || *rows[0].Current.P95 != 6 ||
		rows[0].Baseline == nil || rows[0].Baseline.P50 == nil || *rows[0].Baseline.P50 != 1 ||
		rows[0].Baseline.P95 == nil || *rows[0].Baseline.P95 != 3 ||
		rows[1].Current.P50 != nil || rows[1].Current.P95 != nil || rows[3].Current.P95 != nil ||
		rows[1].Current.Mean != nil || rows[1].Delta != nil || rows[2].Current.Patterns["timeout"] != 1 ||
		rows[2].Current.Samples != 1 || rows[3].Delta == nil || *rows[3].Delta != 6 {
		t.Fatalf("unexpected report: %s", data)
	}
}

func TestMetricSamplePercentiles(t *testing.T) {
	for _, level := range []float64{0, 10} {
		points := []telemetry.MetricPoint{
			{Value: 200 - 19*level},
			{Value: math.NaN()},
			{Value: math.Inf(1)},
			{Value: math.Inf(-1)},
		}
		for range 19 {
			points = append(points, telemetry.MetricPoint{Value: level})
		}
		// 两个窗口均值相同，分别只有一个尖峰和持续高值。
		sample := metricSample(telemetry.StatusPartial, telemetry.DataQuality{}, []telemetry.MetricSeries{{Points: points}})
		if sample.Samples != 20 || sample.Invalid != 3 || sample.Mean == nil || math.Abs(*sample.Mean-10) > 1e-10 ||
			sample.P50 == nil || *sample.P50 != level || sample.P95 == nil || *sample.P95 != level {
			t.Fatalf("level %v: %+v", level, sample)
		}
		if level == 0 {
			data, err := json.Marshal(sample)
			if err != nil || !strings.Contains(string(data), `"p50":0,"p95":0`) {
				t.Fatalf("missing zero percentiles: %s %v", data, err)
			}
		}
	}
}

func TestMetricSampleSkipsPercentiles(t *testing.T) {
	lines := []telemetry.MetricSeries{
		{Metric: map[string]string{"pod": "a"}, Points: []telemetry.MetricPoint{{Value: 2}}},
		{Metric: map[string]string{"pod": "b"}, Points: []telemetry.MetricPoint{{Value: 6}}},
	}
	mixed := metricSample(telemetry.StatusOK, telemetry.DataQuality{}, lines)
	if mixed.Mean == nil || *mixed.Mean != 4 || mixed.P50 != nil || mixed.P95 != nil {
		t.Fatalf("mixed series: %+v", mixed)
	}
	for _, sample := range []windowSample{
		metricSample(telemetry.StatusOK, telemetry.DataQuality{MetricType: telemetry.MetricTypeCounter}, lines[:1]),
		metricSample(telemetry.StatusOK, telemetry.DataQuality{MetricType: telemetry.MetricTypeHistogram}, lines[:1]),
		metricSample(telemetry.StatusFailed, telemetry.DataQuality{}, lines[:1]),
		metricSample(telemetry.StatusOK, telemetry.DataQuality{}, nil),
		metricSample(telemetry.StatusOK, telemetry.DataQuality{}, []telemetry.MetricSeries{
			{Points: []telemetry.MetricPoint{{Value: math.NaN()}}},
		}),
	} {
		if sample.Mean != nil || sample.P50 != nil || sample.P95 != nil {
			t.Fatalf("unexpected sample statistics: %+v", sample)
		}
	}
}

func TestCompareWindowsRejectsInvalidScopeBeforeBatch(t *testing.T) {
	s, req := inspectionSession(t)
	assertRejected := func() {
		t.Helper()
		result, err := s.CompareWindows(req, DelegateRead)
		if err != nil || result.Status == evidence.StatusSuccess || s.backends.Telemetry.MetricStats().Calls != 0 {
			t.Fatalf("expected refusal before metric batch: %+v %v", result, err)
		}
	}
	assertRejected()
	req.BaselineStart, req.BaselineEnd = "2026-01-01T00:00:00Z", req.Start
	assertRejected()
	req.BaselineEnd = "2026-01-01T00:01:00Z"
	req.LogSource = "other"
	assertRejected()
	req.LogSource = ""
	req.TraceSource = "online"
	assertRejected()
	req.TraceSource = ""
	req.Labels = map[string]string{"node": "a"}
	assertRejected()
	req.Labels = nil
	req.Instance = "a:9100"
	assertRejected()
	req.Instance = ""
	req.Metrics = make([]string, inspectionLimit+1)
	assertRejected()
}

func TestInspectPrometheusPointBudget(t *testing.T) {
	s, req := inspectionSession(t)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		step, err := strconv.Atoi(r.URL.Query().Get("step"))
		if err != nil || step < 1 || (86400/step+1)*inspectionLimit > 2000 {
			t.Errorf("bad step %d", step)
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"requests_total"},"values":[[1767225720,"5"]]}]}}`))
	}))
	defer server.Close()
	s.backends.Telemetry = providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"metrics": {
			Kind: telemetry.KindPrometheus, URL: server.URL,
			Tenant: "tenant", Environment: "eval", ServiceLabel: "service", EnvironmentLabel: "env",
			Services: map[string]authz.Permission{"web": authz.PermMetricsRead},
		},
	}))
	req.CaseID, req.Source = "", "metrics"
	req.Metrics = []string{"requests_total"}
	req.BaselineStart, req.BaselineEnd = "2025-12-31T00:00:00Z", "2026-01-01T00:00:00Z"
	result, err := s.CompareWindows(req, DelegateRead)
	data, _ := json.Marshal(result.Data)
	if err != nil || result.Status != evidence.StatusSuccess || !strings.Contains(string(data), "raw counter") || strings.Contains(string(data), `"mean"`) {
		t.Fatalf("counter handling: %+v %v", result, err)
	}
}

func TestPrometheusPacketDropRates(t *testing.T) {
	s, req := inspectionSession(t)
	req.CaseID, req.Source = "", "metrics"
	req.Labels = map[string]string{"node": "a", "device": "eth0"}
	req.Instance = "a:9100"
	req.BaselineStart, req.BaselineEnd = "2026-01-01T00:00:00Z", "2026-01-01T00:00:19Z"
	req.End = "2026-01-01T00:02:19Z"
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const selector = `{device="eth0",env="eval",instance="a:9100",node="a",service="web"}`
		if r.URL.Path == "/api/v1/label/__name__/values" {
			if got := r.URL.Query().Get("match[]"); got != selector {
				t.Errorf("discovery selector: %s", got)
			}
			_, _ = w.Write([]byte(`{"status":"success","data":["packet_drops_total"]}`))
			return
		}
		if got := r.URL.Query().Get("query"); got != "packet_drops_total"+selector {
			t.Errorf("range query: %s", got)
		}
		values := `[[1767225600,"0"],[1767225615,"15"]]`
		if r.URL.Query().Get("start") == req.Start {
			values = `[[1767225720,"75"],[1767225735,"120"]]`
		}
		_, _ = w.Write([]byte(`{"status":"success","data":{"resultType":"matrix","result":[{"metric":{"__name__":"packet_drops_total","node":"a","device":"eth0","instance":"a:9100"},"values":` + values + `}]}}`))
	}))
	defer server.Close()
	s.backends.Telemetry = providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"metrics": {
			Kind: telemetry.KindPrometheus, URL: server.URL,
			Tenant: "tenant", Environment: "eval", ServiceLabel: "service", EnvironmentLabel: "env",
			InstanceLabel: "instance",
			Services:      map[string]authz.Permission{"web": authz.PermMetricsRead},
		},
		"traces": {
			Kind: telemetry.KindTempo, URL: server.URL,
			Tenant: "tenant", Environment: "eval",
			Services: map[string]authz.Permission{"web": authz.PermMetricsRead},
		},
	}))
	for _, key := range []string{"service", "env", "instance"} {
		bad := req
		bad.Labels = map[string]string{key: "other"}
		if result, err := s.InspectService(bad, DelegateRead); err != nil || result.Status == evidence.StatusSuccess {
			t.Fatalf("accepted conflicting %s: %+v %v", key, result, err)
		}
	}
	mixed := req
	mixed.TraceSource = "traces"
	if result, err := s.CompareWindows(mixed, DelegateRead); err != nil || result.Status == evidence.StatusSuccess {
		t.Fatalf("accepted mixed filters: %+v %v", result, err)
	}
	result, err := s.CompareWindows(req, DelegateRead)
	if err != nil || result.Status != evidence.StatusSuccess || result.DataStatus == evidence.DataPartial {
		t.Fatalf("counter comparison: %+v %v", result, err)
	}
	data, err := json.Marshal(result.Data)
	var report struct {
		Request WindowRequest      `json:"request"`
		Signals []windowComparison `json:"signals"`
	}
	if err != nil || json.Unmarshal(data, &report) != nil || len(report.Signals) != 1 {
		t.Fatalf("invalid report: %s %v", data, err)
	}
	if report.Request.Instance != req.Instance || report.Request.Labels["node"] != "a" || report.Request.Labels["device"] != "eth0" {
		t.Fatalf("missing filter provenance: %s", data)
	}
	row := report.Signals[0]
	if row.Current.ObservedRatePerSecond == nil || *row.Current.ObservedRatePerSecond != 3 ||
		row.Baseline == nil || row.Baseline.ObservedRatePerSecond == nil || *row.Baseline.ObservedRatePerSecond != 1 ||
		row.Delta != nil || row.Current.Mean != nil || row.Current.P50 != nil || row.Current.P95 != nil {
		t.Fatalf("counter rates: %s", data)
	}
}

func TestCounterRateRequiresCompleteSeries(t *testing.T) {
	start := time.Unix(100, 0)
	first := telemetry.MetricPoint{Timestamp: start, Value: 2}
	last := telemetry.MetricPoint{Timestamp: start.Add(time.Second), Value: 2}
	line := telemetry.MetricSeries{Points: []telemetry.MetricPoint{first, last}}
	quality := telemetry.DataQuality{MetricType: telemetry.MetricTypeCounter, SampleCount: 2}
	series := []telemetry.MetricSeries{line}
	sample := metricSample(telemetry.StatusOK, quality, series)
	if sample.ObservedRatePerSecond == nil || *sample.ObservedRatePerSecond != 0 || sample.Skipped != "" {
		t.Fatalf("zero rate: %+v", sample)
	}
	assertSkipped := func(status telemetry.QueryStatus, q telemetry.DataQuality, lines []telemetry.MetricSeries) {
		t.Helper()
		q.MetricType = telemetry.MetricTypeCounter
		got := metricSample(status, q, lines)
		if got.ObservedRatePerSecond != nil || got.Skipped == "" {
			t.Fatalf("unexpected counter result: %+v", got)
		}
	}
	assertSkipped(telemetry.StatusPartial, quality, series)
	assertSkipped(telemetry.StatusOK, quality, []telemetry.MetricSeries{line, line})
	for _, q := range []telemetry.DataQuality{
		{MissingRatio: 0.5}, {Truncated: true}, {ResetCount: 1}, {SampleCount: 3},
	} {
		assertSkipped(telemetry.StatusOK, q, series)
	}
	quality.SampleIntervalSeconds = 1
	for _, point := range []telemetry.MetricPoint{
		first,
		{Timestamp: start.Add(-time.Second), Value: 3},
		{Timestamp: start.Add(2 * time.Second), Value: 3},
		{Timestamp: last.Timestamp, Value: 1},
		{Timestamp: last.Timestamp, Value: -1},
		{Timestamp: last.Timestamp, Value: math.NaN()},
		{Timestamp: last.Timestamp, Value: math.Inf(1)},
	} {
		assertSkipped(telemetry.StatusOK, quality, []telemetry.MetricSeries{
			{Points: []telemetry.MetricPoint{first, point}},
		})
	}
}

func TestCompareWindowsMissingLocatorKey(t *testing.T) {
	t.Setenv(telemetry.LocatorKeyEnv, "")
	s, req := inspectionSession(t)
	req.BaselineStart, req.BaselineEnd = "2026-01-01T00:00:00Z", "2026-01-01T00:01:00Z"
	req.TraceSource = "protected"
	result, err := s.CompareWindows(req, DelegateRead)
	data, _ := json.Marshal(result.Data)
	if err != nil || result.DataStatus != evidence.DataPartial || !strings.Contains(string(data), `"status":"failed"`) {
		t.Fatalf("missing key should leave an explicit gap: %+v %v", result, err)
	}
}
