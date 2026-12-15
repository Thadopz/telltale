package telemetry_test

import (
	"os"
	"testing"

	"github.com/Thadopz/telltale/internal/env/telemetry"
	"github.com/gogf/gf/v2/frame/g"
	"github.com/gogf/gf/v2/os/gcfg"
)

func TestTelemetryExampleDiscovery(t *testing.T) {
	raw, err := os.ReadFile("../../../manifest/config/telemetry.example.yaml")
	if err != nil {
		t.Fatal(err)
	}
	adapter, err := gcfg.NewAdapterContent(string(raw))
	if err != nil {
		t.Fatal(err)
	}
	previous := g.Cfg().GetAdapter()
	g.Cfg().SetAdapter(adapter)
	t.Cleanup(func() {
		g.Cfg().SetAdapter(previous)
	})
	sources, err := telemetry.LoadSourcesFromConfig(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	app := sources["metrics_prod"]
	if app.ComparisonStepSeconds != 15 || app.NoiseFloors["inventory_queue_depth"] != 5 {
		t.Fatal("missing window calibration")
	}
	def := app.MetricSemantics["inventory_queue_depth"]
	if def.Type != telemetry.MetricTypeGauge || def.Unit != "items" || len(app.EntityLinks) != 1 {
		t.Fatalf("invalid application discovery configuration: %+v", app)
	}
	link := app.EntityLinks[0]
	nodes := sources[link.TargetSource]
	if nodes.Services[link.TargetService] == "" || link.TargetLabels["host"] != "node" ||
		len(nodes.EntityLinks) != 1 || nodes.EntityLinks[0].TargetLabels["device"] != "device" {
		t.Fatalf("invalid device link: %+v", link)
	}
}
