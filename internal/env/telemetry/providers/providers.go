package providers

import (
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/loki"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/prometheus"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/replay"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers/tempo"
)

// NewDefaultService constructs a unified telemetry Service wired with
// Prometheus, Loki, Tempo, and Replay providers.
func NewDefaultService(opts ...telemetry.ServiceOption) *telemetry.Service {
	prom := prometheus.New()
	allOpts := make([]telemetry.ServiceOption, 0, len(opts)+1)
	allOpts = append(allOpts, telemetry.WithAlertsQuerier(prom))
	allOpts = append(allOpts, opts...)
	return telemetry.NewService([]telemetry.Provider{
		prom,
		loki.New(),
		tempo.New(),
		replay.New(),
	}, allOpts...)
}
