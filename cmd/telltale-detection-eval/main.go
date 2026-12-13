// 离线检测入口只接收匿名案例、窗口起点和校准参数。
package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"slices"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/detection"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
)

type window struct {
	ID    string
	Start int64
}

type observation struct {
	window
	Persistence int
	Metrics     int
	Error       string
	detection.Result
}

func fetch(ctx context.Context, path string, services []string, w window) ([]telemetry.MetricDataset, error) {
	allowed := make(map[string]authz.Permission)
	for _, service := range services {
		allowed[service] = authz.PermMetricsRead
	}
	svc := telemetry.NewService([]telemetry.Provider{replay.New()}, telemetry.WithSources(map[string]telemetry.SourceConfig{
		"local": {
			Kind: telemetry.KindReplay, Tenant: "offline", Environment: "eval",
			Services: allowed, ManifestPath: path,
		},
	}))
	q := telemetry.Query{
		Source: "local", Environment: "eval", CaseID: w.ID,
		Start:       time.Unix(w.Start, 0).UTC().Format(time.RFC3339),
		End:         time.Unix(w.Start+419, 0).UTC().Format(time.RFC3339),
		StepSeconds: 1, Limit: 100,
	}
	var queries []telemetry.Query
	for _, service := range services {
		q.Service = service
		q.Metric = ""
		names, err := svc.DiscoverMetrics(ctx, telemetry.MetricDiscoverRequest{Mode: "names", Query: q})
		if err != nil {
			return nil, err
		}
		if names.Quality.Truncated || names.Status != telemetry.StatusOK {
			return nil, fmt.Errorf("incomplete catalog for %s (%s)", service, names.Status)
		}
		for _, metric := range names.Records {
			q.Metric = metric
			queries = append(queries, q)
		}
	}
	var data []telemetry.MetricDataset
	for batch := range slices.Chunk(queries, telemetry.MaxBatchMetrics) {
		part, err := svc.QueryMetricBatch(ctx, batch)
		if err != nil {
			return nil, err
		}
		if len(part) != len(batch) {
			return nil, fmt.Errorf("incomplete replay batch")
		}
		data = append(data, part...)
	}
	return data, nil
}

func run(path, floorsPath string) error {
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var manifest replay.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	raw, err = os.ReadFile(floorsPath)
	if err != nil {
		return err
	}
	cfg := detection.Config{Threshold: 14.61}
	if err := json.Unmarshal(raw, &cfg.Floors); err != nil {
		return err
	}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{
		UserID: "offline-reader", TenantID: "offline", Roles: []string{"oncall"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	input := json.NewDecoder(os.Stdin)
	output := json.NewEncoder(os.Stdout)
	for {
		var w window
		if err := input.Decode(&w); err == io.EOF {
			return nil
		} else if err != nil {
			return err
		}
		data, readErr := fetch(ctx, path, manifest.Cases[w.ID].Services, w)
		for _, count := range []int{3, 4, 5} {
			cfg.Persistence = count
			row := observation{window: w, Persistence: count, Metrics: len(data)}
			err := readErr
			if err == nil {
				row.Result, err = detection.Scan(data, cfg)
			}
			if err != nil {
				row.Error = err.Error()
				row.Incomplete = true
			}
			if err := output.Encode(row); err != nil {
				return err
			}
		}
	}
}

func main() {
	path := flag.String("manifest", "temp/phase1-review/p5/manifest.json", "offline replay manifest")
	floors := flag.String("floors", "reports/p5/corrected/floors.json", "metric floors")
	flag.Parse()
	if err := run(*path, *floors); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
