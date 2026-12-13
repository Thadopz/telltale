package telemetry_test

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
)

func setupReplayBenchmark(b *testing.B) (*telemetry.Service, context.Context, []telemetry.Query) {
	b.Helper()
	root := b.TempDir()
	var sb strings.Builder
	sb.WriteString("time,svc_cpu,svc_mem,svc_disk,svc_socket\n")
	for i := range 360 {
		fmt.Fprintf(&sb, "%d,%.2f,%.2f,%.2f,%.2f\n", 1705353846+i, 12.5+float64(i%5), 256.0+float64(i%10), 10.0, 5.0)
	}
	if err := os.WriteFile(filepath.Join(root, "metrics.csv"), []byte(sb.String()), 0o644); err != nil {
		b.Fatalf("write metrics: %v", err)
	}
	manifestBytes, _ := json.Marshal(replay.Manifest{
		Cases: map[string]replay.CaseEntry{
			"bench": {
				MetricsFile: "metrics.csv",
				Services:    []string{"svc"},
			},
		},
	})
	manifestPath := filepath.Join(root, "manifest.json")
	if err := os.WriteFile(manifestPath, manifestBytes, 0o644); err != nil {
		b.Fatalf("write manifest: %v", err)
	}
	svc := providers.NewDefaultService(telemetry.WithSources(map[string]telemetry.SourceConfig{
		"bench": {
			Kind:         telemetry.KindReplay,
			Tenant:       "t1",
			Environment:  "eval",
			ManifestPath: manifestPath,
			RootDir:      root,
			Services:     map[string]authz.Permission{"svc": authz.PermMetricsRead},
		},
	}))
	ctx := principalContext("t1", "bench-user", "oncall")
	start := time.Unix(1705353846, 0).UTC()
	queries := make([]telemetry.Query, 0, 4)
	for _, metric := range []string{"cpu", "mem", "disk", "socket"} {
		queries = append(queries, telemetry.Query{
			Source:      "bench",
			Environment: "eval",
			Service:     "svc",
			CaseID:      "bench",
			Start:       start.Format(time.RFC3339),
			End:         start.Add(359 * time.Second).Format(time.RFC3339),
			Metric:      metric,
			StepSeconds: 1,
		})
	}
	return svc, ctx, queries
}

func BenchmarkQueryMetricsCacheHit(b *testing.B) {
	svc, ctx, queries := setupReplayBenchmark(b)
	ds, err := svc.QueryMetrics(ctx, queries[0])
	if err != nil || ds.Status != telemetry.StatusOK {
		b.Fatalf("warmup failed: status=%q err=%v", ds.Status, err)
	}
	b.ResetTimer()
	for b.Loop() {
		if _, err := svc.QueryMetrics(ctx, queries[0]); err != nil {
			b.Fatalf("QueryMetrics failed: %v", err)
		}
	}
	stats := svc.MetricStats()
	if stats.Calls > 0 {
		b.ReportMetric(float64(stats.CacheHits)/float64(stats.Calls)*100, "cache_hit_%")
	}
}

func BenchmarkQueryMetricBatchUncached(b *testing.B) {
	svc, ctx, queries := setupReplayBenchmark(b)
	b.ResetTimer()
	for b.Loop() {
		uncached := providers.NewDefaultService(telemetry.WithCache(nil), telemetry.WithSources(mustSources(b, svc, ctx)))
		if _, err := uncached.QueryMetricBatch(ctx, queries); err != nil {
			b.Fatalf("QueryMetricBatch failed: %v", err)
		}
	}
}

func mustSources(b *testing.B, svc *telemetry.Service, ctx context.Context) map[string]telemetry.SourceConfig {
	b.Helper()
	sources, err := svc.LoadSources(ctx)
	if err != nil {
		b.Fatalf("LoadSources: %v", err)
	}
	return sources
}
