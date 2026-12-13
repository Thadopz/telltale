package telemetry

import (
	"context"
	"fmt"
	"strings"

	"github.com/gogf/gf/v2/frame/g"
)

const DefaultPrometheusURL = "http://127.0.0.1:9090"

func LoadSourcesFromConfig(ctx context.Context) (map[string]SourceConfig, error) {
	v, err := g.Cfg().Get(ctx, "tools.telemetry.sources")
	if err != nil {
		return nil, fmt.Errorf("telemetry configuration unavailable")
	}
	sources := map[string]SourceConfig{}
	if v != nil && v.Scan(&sources) != nil {
		return nil, fmt.Errorf("invalid telemetry configuration")
	}
	return sources, nil
}

func ConfiguredPrometheusBaseURL(ctx context.Context) string {
	val, err := g.Cfg().Get(ctx, "tools.prometheus.base_url")
	if err == nil && val != nil && strings.TrimSpace(val.String()) != "" {
		return strings.TrimRight(strings.TrimSpace(val.String()), "/")
	}
	return DefaultPrometheusURL
}
