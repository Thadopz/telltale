package env

import (
	"math"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/env/telemetry"
)

func noiseFixture() telemetry.MetricDataset {
	window := func(start time.Time) (telemetry.DataQuality, []telemetry.MetricSeries) {
		q := telemetry.DataQuality{
			MetricType: telemetry.MetricTypeGauge, Unit: "seconds",
			WindowStart: start, WindowEnd: start.Add(19 * time.Second),
			SampleCount: 20, SampleIntervalSeconds: 1,
		}
		s := telemetry.MetricSeries{Metric: map[string]string{"host": "a"}}
		for i := 0; i < 20; i++ {
			s.Points = append(s.Points, telemetry.MetricPoint{
				Timestamp: start.Add(time.Duration(i) * time.Second), Value: 0.0004,
			})
		}
		return q, []telemetry.MetricSeries{s}
	}
	base, before := window(time.Unix(100, 0))
	current, after := window(time.Unix(200, 0))
	return telemetry.MetricDataset{
		Status: telemetry.StatusOK, Quality: current, Series: after,
		BaselineStatus: telemetry.StatusOK, BaselineQuality: &base, BaselineSeries: before,
	}
}

func TestNoiseBandAndPersistence(t *testing.T) {
	for _, tc := range []struct {
		count  int
		change float64
		want   string
	}{
		{20, 0.0002, "within_noise_band"},
		{1, 1, "within_noise_band"},
		{11, 0.03, "mixed"},
		{12, 0.03, "sustained_increase"},
		{12, -0.03, "sustained_decrease"},
	} {
		d := noiseFixture()
		for i := 0; i < tc.count; i++ {
			d.Series[0].Points[i].Value += tc.change
		}
		if got := compareNoise(d, 0.001); got.State != tc.want || got.Threshold != 0.001 || got.MAD != 0 {
			t.Errorf("%+v got %+v", tc, got)
		}
	}
	d := noiseFixture()
	for i := range d.BaselineSeries[0].Points {
		d.BaselineSeries[0].Points[i].Value = float64(i%2) * 2
		d.Series[0].Points[i].Value = 5
	}
	d.BaselineSeries[0].Points[19].Value = 10000
	got := compareNoise(d, 0.001)
	if got.BaselineMedian != 1 || got.MAD != 1 || math.Abs(got.Threshold-6.6717) > 1e-8 || got.State != "within_noise_band" {
		t.Fatalf("unstable noise scale %+v", got)
	}
}

func TestNoiseRefusesUnreliableWindows(t *testing.T) {
	for name, change := range map[string]func(*telemetry.MetricDataset){
		"missing": func(d *telemetry.MetricDataset) { d.BaselineQuality = nil },
		"short": func(d *telemetry.MetricDataset) {
			d.Quality.SampleCount = 3
			d.Quality.WindowEnd = d.Quality.WindowStart.Add(2 * time.Second)
			d.Series[0].Points = d.Series[0].Points[:3]
		},
		"multi":     func(d *telemetry.MetricDataset) { d.Series = append(d.Series, d.Series[0]) },
		"host":      func(d *telemetry.MetricDataset) { d.BaselineSeries[0].Metric["host"] = "b" },
		"counter":   func(d *telemetry.MetricDataset) { d.Quality.MetricType = telemetry.MetricTypeCounter },
		"warning":   func(d *telemetry.MetricDataset) { d.Warnings = []string{"incomplete"} },
		"gap":       func(d *telemetry.MetricDataset) { d.Series[0].Points[2].Timestamp = d.Series[0].Points[1].Timestamp },
		"invalid":   func(d *telemetry.MetricDataset) { d.BaselineSeries[0].Points[4].Value = math.NaN() },
		"truncated": func(d *telemetry.MetricDataset) { d.Quality.Truncated = true },
	} {
		t.Run(name, func(t *testing.T) {
			d := noiseFixture()
			change(&d)
			if got := compareNoise(d, 0.001); got.State != "insufficient" || got.Reason == "" {
				t.Fatalf("unreliable comparison %+v", got)
			}
		})
	}
}
