// 本地评测适配器只注册离线数据源，不读取生产配置。
package main

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"strconv"
	"time"

	"github.com/Thadopz/telltale/internal/authz"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
)

func main() {
	path := flag.String("manifest", "", "offline replay manifest")
	id := flag.String("case", "", "anonymous case ID")
	start := flag.Int64("start", 0, "inclusive Unix second")
	end := flag.Int64("end", 0, "inclusive Unix second")
	flag.Parse()
	if err := export(*path, *id, *start, *end, os.Stdout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func export(path, id string, start, end int64, output io.Writer) error {
	if start < 0 || end <= start || end-start >= 2000 {
		return fmt.Errorf("expected 2 to 2000 one-second samples")
	}
	raw, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	var manifest replay.Manifest
	if err := json.Unmarshal(raw, &manifest); err != nil {
		return err
	}
	entry, ok := manifest.Cases[id]
	if !ok || len(entry.Services) == 0 {
		return fmt.Errorf("case or service catalog unavailable")
	}
	allowed := make(map[string]authz.Permission)
	for _, service := range entry.Services {
		allowed[service] = authz.PermMetricsRead
	}
	ctx := authz.WithPrincipal(context.Background(), authz.Principal{
		UserID: "offline-reader", TenantID: "offline", Roles: []string{"oncall"},
	})
	ctx = authz.WithAgentScope(ctx, authz.AgentScopeObservability)
	svc := telemetry.NewService([]telemetry.Provider{replay.New()}, telemetry.WithSources(map[string]telemetry.SourceConfig{
		"local": {
			Kind: telemetry.KindReplay, Tenant: "offline", Environment: "eval",
			Services: allowed, ManifestPath: path,
		},
	}))
	header := []string{"time"}
	var queries []telemetry.Query
	for _, service := range entry.Services {
		q := telemetry.Query{
			Service: service, Source: "local", Environment: "eval", CaseID: id,
			Start:       time.Unix(start, 0).UTC().Format(time.RFC3339),
			End:         time.Unix(end, 0).UTC().Format(time.RFC3339),
			StepSeconds: 1, Limit: 100,
		}
		catalog, err := svc.DiscoverMetrics(ctx, telemetry.MetricDiscoverRequest{Mode: "names", Query: q})
		if err != nil {
			return err
		}
		if catalog.Quality.Truncated {
			return fmt.Errorf("incomplete metric catalog")
		}
		for _, metric := range catalog.Records {
			q.Metric = metric
			queries = append(queries, q)
			header = append(header, service+"_"+metric)
		}
	}
	if len(queries) == 0 {
		return fmt.Errorf("no metrics discovered")
	}
	rows := make([][]string, end-start+1)
	for i := range rows {
		rows[i] = make([]string, len(header))
		rows[i][0] = strconv.FormatInt(start+int64(i), 10)
	}
	for offset := 0; offset < len(queries); offset += telemetry.MaxBatchMetrics {
		part := queries[offset:min(offset+telemetry.MaxBatchMetrics, len(queries))]
		datasets, err := svc.QueryMetricBatch(ctx, part)
		if err != nil {
			return err
		}
		for j, data := range datasets {
			if data.Status == telemetry.StatusUnavailable && data.Quality.MissingRatio == 1 {
				continue
			}
			if len(data.Series) != 1 || data.Quality.Truncated {
				return fmt.Errorf("unexpected replay series count or truncation")
			}
			series := data.Series[0]
			col := offset + j + 1
			if series.Metric["service"]+"_"+series.Metric["__name__"] != header[col] {
				return fmt.Errorf("incorrect replay metric binding")
			}
			for _, point := range series.Points {
				index := point.Timestamp.Unix() - start
				if index < 0 || index >= int64(len(rows)) || point.Timestamp.Nanosecond() != 0 || rows[index][col] != "" {
					return fmt.Errorf("invalid replay sample grid")
				}
				rows[index][col] = strconv.FormatFloat(point.Value, 'g', -1, 64)
			}
		}
	}
	writer := csv.NewWriter(output)
	if err := writer.Write(header); err != nil {
		return err
	}
	return writer.WriteAll(rows)
}
