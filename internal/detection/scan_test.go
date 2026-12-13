package detection

import (
	"math"
	"testing"
	"time"

	"github.com/Thadopz/telltale/internal/env/telemetry"
)

func fixture(service, metric string, baseline float64, tail ...float64) telemetry.MetricDataset {
	start := time.Unix(97, 0).UTC()
	series := telemetry.MetricSeries{
		Metric: map[string]string{"service": service, "__name__": metric},
	}
	for i := range (history + len(tail)) * 15 {
		value := baseline
		if i >= history*15 {
			value = tail[i/15-history]
		}
		series.Points = append(series.Points, telemetry.MetricPoint{
			Timestamp: start.Add(time.Duration(i) * time.Second),
			Value:     value,
		})
	}
	return telemetry.MetricDataset{
		Status: telemetry.StatusOK,
		Quality: telemetry.DataQuality{
			WindowStart:           start,
			WindowEnd:             series.Points[len(series.Points)-1].Timestamp,
			SampleIntervalSeconds: 1,
			QueryDigest:           service + "-" + metric,
		},
		Series: []telemetry.MetricSeries{series},
	}
}

func counterFixture(tail ...float64) telemetry.MetricDataset {
	ds := fixture("svc", "requests_total", 2, tail...)
	ds.Quality.MetricType = telemetry.MetricTypeCounter
	ds.Quality.SampleIntervalSeconds = 5
	ds.Quality.WindowEnd = ds.Quality.WindowEnd.Add(time.Second)
	var samples []telemetry.MetricPoint
	total := 100.0
	for i, point := range ds.Series[0].Points {
		if i%5 == 0 {
			samples = append(samples, telemetry.MetricPoint{Timestamp: point.Timestamp, Value: total})
		}
		total += point.Value
	}
	ds.Series[0].Points = append(samples, telemetry.MetricPoint{Timestamp: ds.Quality.WindowEnd, Value: total})
	return ds
}

func TestCounterRates(t *testing.T) {
	steady := counterFixture(2, 2, 2, 2, 2, 2, 2, 2, 2, 2)
	got, err := Scan([]telemetry.MetricDataset{steady}, Config{Threshold: 2})
	if err != nil || got.Incomplete || len(got.Candidates) != 0 {
		t.Fatalf("steady counter = %+v, %v", got, err)
	}
	spike := counterFixture(8, 8, 8, 8, 8)
	got, err = Scan([]telemetry.MetricDataset{spike}, Config{})
	if err != nil || got.Incomplete || len(got.Candidates) != 1 ||
		got.Candidates[0].Baseline != 2 || got.Candidates[0].Current != 8 ||
		!got.FirstTrigger.Equal(spike.Quality.WindowEnd) {
		t.Fatalf("rate change = %+v, %v", got, err)
	}
	spike.Series[0].Points = spike.Series[0].Points[:len(spike.Series[0].Points)-1]
	got, err = Scan([]telemetry.MetricDataset{spike}, Config{})
	if err == nil || !got.Incomplete || got.Skipped != 1 {
		t.Fatalf("missing right endpoint = %+v, %v", got, err)
	}
}

func TestCounterDiscontinuity(t *testing.T) {
	for _, reset := range []bool{true, false} {
		ds := counterFixture(2, 2, 2, 2, 2, 8, 8, 8, 8, 8, 8, 8)
		points := ds.Series[0].Points
		index := (history+8)*3 + 1
		if reset {
			offset := points[index].Value
			for i := index; i < len(points); i++ {
				points[i].Value -= offset
			}
		} else {
			ds.Series[0].Points = append(points[:index], points[index+1:]...)
		}
		got, err := Scan([]telemetry.MetricDataset{ds}, Config{})
		if err != nil || !got.Incomplete || got.Skipped != 0 || len(got.Candidates) != 0 {
			t.Fatalf("discontinuity reset=%v: %+v, %v", reset, got, err)
		}
	}
}

func TestHistogramSkipped(t *testing.T) {
	ds := fixture("svc", "latency_bucket", 2, 8, 8, 8, 8, 8)
	ds.Quality.MetricType = telemetry.MetricTypeHistogram
	got, err := Scan([]telemetry.MetricDataset{ds}, Config{})
	if err == nil || !got.Incomplete || got.Skipped != 1 || len(got.Candidates) != 0 {
		t.Fatalf("histogram = %+v, %v", got, err)
	}
}

func TestDefaultAndExplicitPersistence(t *testing.T) {
	input := []telemetry.MetricDataset{fixture("svc", "cpu", 10, 18, 18, 18, 18, 18)}
	for _, persistence := range []int{0, 3, 4} {
		got, err := Scan(input, Config{Persistence: persistence})
		expected := persistence
		if expected == 0 {
			expected = 5
		}
		trigger := input[0].Quality.WindowStart.Add(time.Duration(8+expected) * bucketWidth)
		if err != nil || !got.FirstTrigger.Equal(trigger) {
			t.Fatalf("persistence %d = %+v, %v", persistence, got, err)
		}
	}
}

func TestFirstTriggerIncludesExcludedService(t *testing.T) {
	input := []telemetry.MetricDataset{
		fixture("early", "cpu", 10, 20, 20, 20, 10, 10, 10, 10),
		fixture("c", "cpu", 10, 10, 25, 25, 25, 25, 25, 25),
		fixture("b", "cpu", 10, 10, 25, 25, 25, 25, 25, 25),
		fixture("a", "mem", 10, 10, 25, 25, 25, 25, 25, 25),
		fixture("a", "cpu", 10, 10, 20, 20, 20, 50, 32, 40),
	}
	got, err := Scan(input, Config{Persistence: 3})
	start := input[0].Quality.WindowStart
	if err != nil || got.Incomplete || len(got.Candidates) != 3 || !got.FirstTrigger.Equal(start.Add(165*time.Second)) {
		t.Fatalf("scan = %+v, %v", got, err)
	}
	first := got.Candidates[0]
	if first.QueryDigest != "a-cpu" || first.Score != 44 || first.Baseline != 10 || first.Current != 40 ||
		!first.PeakAt.Equal(start.Add(225*time.Second)) ||
		!first.Onset.Equal(start.Add(135*time.Second)) || !first.TriggeredAt.Equal(start.Add(180*time.Second)) ||
		got.Candidates[1].Service != "b" || got.Candidates[2].Service != "c" {
		t.Fatalf("ranking or timing = %+v", got)
	}
}

func TestPersistenceExceedsAvailableBuckets(t *testing.T) {
	ds := fixture("svc", "cpu", 10, 30, 30, 30)
	got, err := Scan([]telemetry.MetricDataset{ds}, Config{Persistence: math.MaxInt})
	if err == nil || !got.Incomplete || got.Skipped != 1 {
		t.Fatalf("oversized persistence = %+v, %v", got, err)
	}
}

func TestZeroBaseline(t *testing.T) {
	input := []telemetry.MetricDataset{fixture("svc", "svc_error-rate", 0, 0.5, 0.5, 0.5, 0.5, 0.5)}
	got, err := Scan(input, Config{})
	if err != nil || !got.FloorFallback || len(got.Candidates) != 0 {
		t.Fatalf("fallback = %+v, %v", got, err)
	}
	got, err = Scan(input, Config{Floors: map[string]float64{"error": 0.025}})
	if err != nil || got.FloorFallback || len(got.Candidates) != 1 || got.Candidates[0].Score != 20 {
		t.Fatalf("calibrated = %+v, %v", got, err)
	}
}

func TestGapBreaksPersistence(t *testing.T) {
	ds := fixture("svc", "cpu", 10, 10, 10, 30, 30, 30, 30, 30)
	ds.Quality.WindowEnd = ds.Quality.WindowEnd.Add(time.Second)
	points := ds.Series[0].Points
	ds.Series[0].Points = append(points[:181], points[182:]...)
	got, err := Scan([]telemetry.MetricDataset{ds}, Config{Persistence: 3})
	if err != nil || !got.Incomplete || got.Skipped != 0 || len(got.Candidates) != 0 {
		t.Fatalf("gap = %+v, %v", got, err)
	}
	ds.Series[0].Points[2].Value = math.NaN()
	if got, err = Scan([]telemetry.MetricDataset{ds}, Config{Persistence: 3}); err == nil || !got.Incomplete || got.Skipped != 1 {
		t.Fatalf("bad baseline = %+v, %v", got, err)
	}
}

func TestEvidenceCoverage(t *testing.T) {
	ds := fixture("svc", "cpu", 10, 10, 10, 10, 10, 10)
	for _, status := range []telemetry.QueryStatus{telemetry.StatusFailed, telemetry.StatusEmpty, telemetry.StatusUnavailable} {
		ds.Status = status
		got, err := Scan([]telemetry.MetricDataset{ds}, Config{})
		if err == nil || !got.Incomplete || got.Skipped != 1 {
			t.Fatalf("%s = %+v, %v", status, got, err)
		}
	}
	ds.Status = telemetry.StatusPartial
	got, err := Scan([]telemetry.MetricDataset{ds}, Config{})
	if err != nil || !got.Incomplete || len(got.Candidates) != 0 {
		t.Fatalf("partial = %+v, %v", got, err)
	}
	other := ds
	other.Quality.WindowEnd = ds.Quality.WindowEnd.Add(time.Minute)
	if _, err := Scan([]telemetry.MetricDataset{ds, other}, Config{}); err == nil {
		t.Fatal("accepted mismatched windows")
	}
}
