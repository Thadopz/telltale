package env

import (
	"maps"
	"math"
	"slices"
	"time"

	"github.com/Thadopz/telltale/internal/env/telemetry"
)

// A comparison describes one gauge, never the cause or health of the service.
type noiseComparison struct {
	State          string  `json:"state"`
	Reason         string  `json:"reason,omitempty"`
	BaselineMedian float64 `json:"baseline_median"`
	MAD            float64 `json:"baseline_mad"`
	Threshold      float64 `json:"absolute_threshold"`
	Above          int     `json:"above_band"`
	Below          int     `json:"below_band"`
}

func gaugeValues(q telemetry.DataQuality, series telemetry.MetricSeries) []float64 {
	if q.MetricType != telemetry.MetricTypeGauge || q.Truncated || q.MissingRatio != 0 ||
		q.SampleIntervalSeconds < 1 || q.SampleIntervalSeconds > 86400 ||
		q.WindowStart.IsZero() || !q.WindowEnd.After(q.WindowStart) {
		return nil
	}
	step := time.Duration(q.SampleIntervalSeconds) * time.Second
	count := len(series.Points)
	if count < 12 || count != q.SampleCount || count != int(q.WindowEnd.Sub(q.WindowStart)/step)+1 {
		return nil
	}
	values := make([]float64, count)
	for i, p := range series.Points {
		if !p.Timestamp.Equal(q.WindowStart.Add(time.Duration(i)*step)) ||
			math.IsInf(p.Value, 0) || math.IsNaN(p.Value) {
			return nil
		}
		values[i] = p.Value
	}
	return values
}

func sampleMedian(values []float64) float64 {
	slices.Sort(values)
	mid := len(values) / 2
	if len(values)%2 != 0 {
		return values[mid]
	}
	return values[mid-1]/2 + values[mid]/2
}

func compareNoise(d telemetry.MetricDataset, floor float64) *noiseComparison {
	missing := func(reason string) *noiseComparison {
		return &noiseComparison{State: "insufficient", Reason: reason}
	}
	if floor <= 0 || math.IsNaN(floor) || math.IsInf(floor, 0) {
		return missing("invalid noise floor")
	}
	base := d.BaselineQuality
	if base == nil || d.Status != telemetry.StatusOK || d.BaselineStatus != telemetry.StatusOK ||
		len(d.Warnings) != 0 || len(d.Series) != 1 || len(d.BaselineSeries) != 1 ||
		!maps.Equal(d.Series[0].Metric, d.BaselineSeries[0].Metric) ||
		!base.WindowEnd.Before(d.Quality.WindowStart) || base.Unit != d.Quality.Unit ||
		base.SampleIntervalSeconds != d.Quality.SampleIntervalSeconds {
		return missing("need matching complete single-series windows")
	}
	history := gaugeValues(*base, d.BaselineSeries[0])
	current := gaugeValues(d.Quality, d.Series[0])
	if history == nil || current == nil {
		return missing("need at least 12 contiguous gauge evaluations per window")
	}
	center := sampleMedian(history)
	for i, v := range history {
		history[i] = math.Abs(v - center)
	}
	mad := sampleMedian(history)
	threshold := max(floor, 4.5*1.4826*mad)
	if math.IsInf(threshold, 0) {
		return missing("noise scale overflow")
	}
	out := &noiseComparison{BaselineMedian: center, MAD: mad, Threshold: threshold}
	for _, v := range current {
		if v-center > threshold {
			out.Above++
		} else if center-v > threshold {
			out.Below++
		}
	}
	n := len(current)
	switch {
	case out.Above*5 >= n*3:
		out.State = "sustained_increase"
	case out.Below*5 >= n*3:
		out.State = "sustained_decrease"
	case (n-out.Above-out.Below)*5 >= n*3:
		out.State = "within_noise_band"
	default:
		out.State = "mixed"
	}
	return out
}
