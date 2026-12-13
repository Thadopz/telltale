package runtime

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/actions"
	"github.com/Thadopz/telltale/internal/appconfig"
	"github.com/Thadopz/telltale/internal/consolidation"
	"github.com/Thadopz/telltale/internal/diagnosis"
	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/Thadopz/telltale/internal/env/telemetry/providers"
	"github.com/Thadopz/telltale/internal/memory"
	"github.com/Thadopz/telltale/internal/observability"
	"github.com/Thadopz/telltale/internal/runner"
	"github.com/Thadopz/telltale/internal/runner/codex"
	"github.com/Thadopz/telltale/internal/runner/eino"
	"github.com/Thadopz/telltale/internal/storage"
	"github.com/gogf/gf/v2/frame/g"
)

// Runtime owns the shared dependencies used by CLI, HTTP, and watcher
// adapters. Adapters should depend on Diagnostic, not initialize models or
// storage themselves.
type Runtime struct {
	Telemetry     *telemetry.Service
	Diagnostic    diagnosis.DiagnosticService
	Memory        *mem.MemoryWorker
	Consolidation *consolidation.Engine
	Close         func(context.Context) error
}

// New initializes one local Telltale runtime from the active configuration.
// Configuration must be selected before calling this function.
func New(ctx context.Context) (*Runtime, error) {
	if err := appconfig.ValidateRuntimeSecurity(ctx); err != nil {
		return nil, err
	}
	executor, err := configuredRunner(ctx)
	if err != nil {
		return nil, err
	}
	if err := storage.Initialize(ctx); err != nil {
		return nil, fmt.Errorf("initialize storage: %w", err)
	}
	if err := actions.Configure(ctx); err != nil {
		return nil, fmt.Errorf("configure actions: %w", err)
	}
	consolidator, err := NewConsolidation(ctx)
	if err != nil {
		return nil, fmt.Errorf("configure consolidation: %w", err)
	}
	shutdown, err := observability.Init(ctx)
	if err != nil {
		return nil, fmt.Errorf("initialize observability: %w", err)
	}
	svc := providers.NewDefaultService()
	return &Runtime{
		Telemetry:     svc,
		Diagnostic:    diagnosis.NewService(telemetryRunner{executor, svc}),
		Memory:        mem.NewMemoryWorker(),
		Consolidation: consolidator,
		Close:         shutdown,
	}, nil
}

type telemetryRunner struct {
	runner.DiagnoseRunner
	service *telemetry.Service
}

func (r telemetryRunner) Run(ctx context.Context, req runner.Request) (runner.Result, error) {
	return r.DiagnoseRunner.Run(telemetry.WithService(ctx, r.service), req)
}

func (r telemetryRunner) Stream(ctx context.Context, req runner.Request, sink runner.EventSink) (runner.Result, error) {
	return r.DiagnoseRunner.Stream(telemetry.WithService(ctx, r.service), req, sink)
}

func configuredRunner(ctx context.Context) (runner.DiagnoseRunner, error) {
	kind, err := g.Cfg().Get(ctx, "agent.runner", "eino")
	if err != nil {
		return nil, err
	}
	switch strings.TrimSpace(kind.String()) {
	case "", "eino":
		return eino.Runner{}, nil
	case "codex":
		command, err := g.Cfg().Get(ctx, "runner.codex.command", "codex")
		if err != nil {
			return nil, err
		}
		model, err := g.Cfg().Get(ctx, "runner.codex.model", "")
		if err != nil {
			return nil, err
		}
		timeout, err := g.Cfg().Get(ctx, "runner.codex.timeout", "120s")
		if err != nil {
			return nil, err
		}
		duration, err := time.ParseDuration(timeout.String())
		if err != nil {
			return nil, fmt.Errorf("runner.codex.timeout: %w", err)
		}
		return codex.New(codex.Config{
			Command: strings.TrimSpace(command.String()),
			Model:   strings.TrimSpace(model.String()),
			Timeout: duration,
		}, NewEnvironment)
	default:
		return nil, fmt.Errorf("unsupported agent.runner %q", kind.String())
	}
}

// NewRuntime is the descriptive alias used by adapters that want to make the
// bootstrap boundary explicit.
func NewRuntime(ctx context.Context) (*Runtime, error) {
	return New(ctx)
}

// CloseWithTimeout is convenient for command entrypoints that need to flush
// telemetry without keeping the process alive indefinitely.
func CloseWithTimeout(r *Runtime) error {
	if r == nil || r.Close == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	return r.Close(ctx)
}
