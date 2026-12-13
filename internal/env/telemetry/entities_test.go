package telemetry_test

import (
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
)

func entityFixture(t *testing.T, response func(string) string) (map[string]telemetry.SourceConfig, telemetry.EntityRequest) {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/api/v1/query_range" {
			t.Errorf("unexpected path %s", r.URL.Path)
		}
		fmt.Fprintf(w, `{"status":"success","data":{"resultType":"matrix","result":[%s]}}`, response(r.URL.Query().Get("query")))
	}))
	t.Cleanup(server.Close)
	app := telemetry.SourceConfig{
		Kind: telemetry.KindPrometheus, URL: server.URL, Tenant: "t1", Environment: "prod",
		ServiceLabel: "service", EnvironmentLabel: "env", InstanceLabel: "instance",
		Services: map[string]authz.Permission{"app": authz.PermMetricsRead},
		EntityLinks: []telemetry.EntityLink{{
			Metric:       "pod_info",
			Labels:       map[string]string{"pod": "pod_name", "node": "node"},
			TargetSource: "infra", TargetService: "host",
			TargetLabels: map[string]string{"instance": "node"},
		}},
	}
	host := app
	host.Services = map[string]authz.Permission{"host": authz.PermMetricsRead}
	host.EntityLinks = []telemetry.EntityLink{{
		Metric: "device_info",
		Labels: map[string]string{"device": "device"},
	}}
	return map[string]telemetry.SourceConfig{"prom": app, "infra": host}, telemetry.EntityRequest{Query: telemetry.Query{
		Source: "prom", Service: "app", Environment: "prod",
		Start: "2023-11-14T22:13:20Z", End: "2023-11-14T22:14:20Z",
	}}
}

const podSample = `{"metric":{"__name__":"pod_info","env":"prod","service":"app","pod_name":"p1","node":"n1","token":"hidden"},"values":[[1700000000,"1"]]}`

func TestResolveEntitiesFollowAuthorizedSeries(t *testing.T) {
	sources, req := entityFixture(t, func(selector string) string {
		switch selector {
		case `pod_info{env="prod",service="app"}`:
			return podSample + "," + strings.NewReplacer("p1", "p2", "n1", "n2").Replace(podSample)
		case `device_info{env="prod",instance="n1",service="host"}`:
			return `{"metric":{"__name__":"device_info","env":"prod","service":"host","instance":"n1","device":"sda"},"values":[[1700000030,"1"]]}`
		case `disk_bytes{device="sda",env="prod",instance="n1",service="host"}`:
			return ""
		default:
			t.Errorf("unexpected selector %s", selector)
			return ""
		}
	})
	svc := providers.NewDefaultService(telemetry.WithSources(sources))
	ctx := principalContext("t1", "u1", "oncall")
	first, err := svc.ResolveEntities(ctx, req)
	if err != nil || first.Status != telemetry.StatusOK || len(first.Records) != 2 || !first.Ambiguous {
		t.Fatalf("first hop %+v %v", first, err)
	}
	for i, record := range first.Records {
		node := fmt.Sprintf("n%d", i+1)
		if record.Entities["pod"] != fmt.Sprintf("p%d", i+1) || record.Entities["node"] != node ||
			record.NextQuery.Labels["instance"] != node || record.QueryDigest == "" || len(record.Entities) != 2 {
			t.Fatalf("wrong association %+v", record)
		}
	}
	second, err := svc.ResolveEntities(ctx, telemetry.EntityRequest{Query: first.Records[0].NextQuery})
	if err != nil || second.Ambiguous || len(second.Records) != 1 || second.Records[0].Entities["device"] != "sda" {
		t.Fatalf("second hop %+v %v", second, err)
	}
	next := second.Records[0].NextQuery
	next.Metric = "disk_bytes"
	if _, err := svc.QueryMetrics(ctx, next); err != nil {
		t.Fatal(err)
	}
}

func TestResolveEntitiesUnverifiedSamples(t *testing.T) {
	for _, sample := range []string{
		"", strings.Replace(podSample, "app", "other", 1), strings.Replace(podSample, "prod", "dev", 1),
		strings.Replace(podSample, "pod_info", "other", 1), strings.Replace(podSample, "node", "unknown", 1),
		strings.Replace(podSample, "1700000000", "1699999999", 1), strings.Replace(podSample, `"1"`, `"0"`, 1),
		strings.Replace(podSample, `[1700000000,"1"]`, "", 1), strings.Replace(podSample, "n1", "password=hidden", 1),
	} {
		sources, req := entityFixture(t, func(string) string {
			return sample
		})
		svc := providers.NewDefaultService(telemetry.WithSources(sources))
		result, err := svc.ResolveEntities(principalContext("t1", "u1", "oncall"), req)
		if err != nil || len(result.Records) != 0 || !result.Ambiguous || result.Status == telemetry.StatusOK {
			t.Fatalf("unverified sample %s %+v %v", sample, result, err)
		}
	}
}

func TestResolveEntitiesTruncationAndScope(t *testing.T) {
	sources, req := entityFixture(t, func(string) string {
		return podSample + "," + podSample
	})
	req.Query.Limit = 1
	svc := providers.NewDefaultService(telemetry.WithSources(sources))
	ctx := principalContext("t1", "u1", "oncall")
	result, err := svc.ResolveEntities(ctx, req)
	raw, _ := json.Marshal(result)
	if err != nil || result.Status != telemetry.StatusPartial || !result.Truncated || !result.Ambiguous || len(result.Records) != 1 || strings.Contains(string(raw), "hidden") {
		t.Fatalf("truncation %s %v", raw, err)
	}
	req.Query.Instance = "x"
	for _, labels := range []map[string]string{{"service": "other"}, {"env": "test"}, {"instance": "y"}, {"__name__": "other"}} {
		req.Query.Labels = labels
		if _, err := svc.ResolveEntities(ctx, req); err == nil {
			t.Fatalf("scope override accepted: %v", labels)
		}
	}
	req.Query.Labels = nil
	if missing, err := svc.ResolveEntities(ctx, req); err != nil || len(missing.Records) != 0 {
		t.Fatalf("missing instance %+v %v", missing, err)
	}
}

func TestResolveEntitiesUnavailable(t *testing.T) {
	sources, req := entityFixture(t, func(string) string {
		t.Error("unauthorized mapping queried")
		return ""
	})
	ctx := principalContext("t1", "u1", "oncall")
	check := func() {
		t.Helper()
		svc := providers.NewDefaultService(telemetry.WithSources(sources))
		result, err := svc.ResolveEntities(ctx, req)
		raw, _ := json.Marshal(result)
		if err != nil || result.Status != telemetry.StatusUnavailable || len(result.Records) != 0 || strings.Contains(string(raw), "infra") || strings.Contains(string(raw), "pod_info") {
			t.Fatalf("unavailable %s %v", raw, err)
		}
	}
	host := sources["infra"]
	for _, change := range []func(*telemetry.SourceConfig){
		func(dst *telemetry.SourceConfig) {
			dst.Tenant = "other"
		},
		func(dst *telemetry.SourceConfig) {
			dst.Environment = "dev"
		},
		func(dst *telemetry.SourceConfig) {
			dst.Permission = "ungranted"
		},
	} {
		dst := host
		change(&dst)
		sources["infra"] = dst
		check()
	}
	sources["infra"] = host
	app := sources["prom"]
	app.EntityLinks[0].TargetLabels = map[string]string{"service": "node"}
	check()
	app.EntityLinks[0].TargetLabels = nil
	check()
	app.Kind = telemetry.KindReplay
	app.ManifestPath = "unused"
	sources["prom"] = app
	check()
}
