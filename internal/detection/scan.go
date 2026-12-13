// Package detection ranks sustained metric increases for investigation.
package detection

import (
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/env/telemetry"
)

const (
	DefaultPersistence = 5
	DefaultThreshold   = 14.61

	bucketWidth = 15 * time.Second
	history     = 8
)

type Config struct {
	Persistence int                `json:"persistence"`
	Threshold   float64            `json:"threshold"`
	Floors      map[string]float64 `json:"floors"`
}

type Candidate struct {
	Service       string    `json:"service"`
	Metric        string    `json:"metric"`
	Score         float64   `json:"score"`
	Onset         time.Time `json:"onset"`
	TriggeredAt   time.Time `json:"triggered_at"`
	PeakAt        time.Time `json:"peak_at"`
	FloorFallback bool      `json:"floor_fallback"`
	Baseline      float64   `json:"baseline"`
	Current       float64   `json:"current"` // 峰值持续窗口末桶的均值，PeakAt 为该桶右边界。
	QueryDigest   string    `json:"query_digest"`
}

type Result struct {
	FirstTrigger  time.Time   `json:"first_trigger"`
	FloorFallback bool        `json:"floor_fallback"`
	Candidates    []Candidate `json:"candidates"`
	Incomplete    bool        `json:"incomplete"`
	Skipped       int         `json:"skipped"`
}

func finite(value float64) bool {
	return !math.IsNaN(value) && !math.IsInf(value, 0)
}

func Scan(data []telemetry.MetricDataset, cfg Config) (Result, error) {
	result := Result{Candidates: []Candidate{}}
	if cfg.Persistence < 0 || !finite(cfg.Threshold) || cfg.Threshold < 0 {
		return Result{Incomplete: true}, errors.New("invalid persistence or threshold")
	}
	for _, floor := range cfg.Floors {
		if !finite(floor) || floor <= 0 {
			return Result{Incomplete: true}, errors.New("metric floors must be positive and finite")
		}
	}
	if cfg.Persistence == 0 {
		cfg.Persistence = DefaultPersistence
	}
	if cfg.Threshold == 0 {
		cfg.Threshold = DefaultThreshold
	}
	var start, end time.Time
	best := make(map[string]Candidate)
	usable := 0
	for _, dataset := range data {
		q := dataset.Quality
		if (dataset.Status != telemetry.StatusOK && dataset.Status != telemetry.StatusPartial) ||
			len(dataset.Series) == 0 || q.WindowStart.IsZero() || !q.WindowEnd.After(q.WindowStart) ||
			strings.TrimSpace(q.QueryDigest) == "" {
			result.Skipped += max(1, len(dataset.Series))
			result.Incomplete = true
			continue
		}
		if start.IsZero() {
			start, end = q.WindowStart, q.WindowEnd
		} else if !start.Equal(q.WindowStart) || !end.Equal(q.WindowEnd) {
			return Result{Incomplete: true}, errors.New("metric windows do not match")
		}
		if dataset.Status == telemetry.StatusPartial || q.Truncated || q.MissingRatio > 0 {
			result.Incomplete = true
		}
		for _, series := range dataset.Series {
			candidate, complete, valid := scanSeries(series, q, cfg)
			if !complete || !valid {
				result.Incomplete = true
			}
			if !valid {
				result.Skipped++
				continue
			}
			usable++
			result.FloorFallback = result.FloorFallback || candidate.FloorFallback
			if !candidate.TriggeredAt.IsZero() &&
				(result.FirstTrigger.IsZero() || candidate.TriggeredAt.Before(result.FirstTrigger)) {
				result.FirstTrigger = candidate.TriggeredAt
			}
			prev, found := best[candidate.Service]
			if candidate.Score > cfg.Threshold && (!found || rank(candidate, prev) < 0) {
				best[candidate.Service] = candidate
			}
		}
	}
	if usable == 0 {
		result.Incomplete = true
		return result, errors.New("no usable metric series")
	}
	for _, candidate := range best {
		result.Candidates = append(result.Candidates, candidate)
	}
	slices.SortFunc(result.Candidates, rank)
	result.Candidates = result.Candidates[:min(3, len(result.Candidates))]
	return result, nil
}

func rank(a, b Candidate) int {
	if a.Score > b.Score {
		return -1
	}
	if a.Score < b.Score {
		return 1
	}
	if a.Service != b.Service {
		return strings.Compare(a.Service, b.Service)
	}
	if a.Metric != b.Metric {
		return strings.Compare(a.Metric, b.Metric)
	}
	if !a.Onset.Equal(b.Onset) {
		return a.Onset.Compare(b.Onset)
	}
	return strings.Compare(a.QueryDigest, b.QueryDigest)
}

type bucket struct {
	sum  float64
	mask uint16
	bad  bool
}

// 将 [t, t+step] 的增量记在左端点，最后一个桶必须有右边界采样。
// 缺点、重置和重复时间戳都不能用于计算跨越该位置的速率。
func counterRates(points []telemetry.MetricPoint, step time.Duration) []telemetry.MetricPoint {
	rates := make([]telemetry.MetricPoint, 0, len(points))
	for i := 1; i < len(points); i++ {
		left, right := points[i-1], points[i]
		if !right.Timestamp.After(left.Timestamp) {
			return nil
		}
		if right.Timestamp.Sub(left.Timestamp) != step || left.Value < 0 || right.Value < left.Value {
			continue
		}
		rates = append(rates, telemetry.MetricPoint{
			Timestamp: left.Timestamp,
			Value:     (right.Value - left.Value) / step.Seconds(),
		})
	}
	return rates
}

// 同时支持闭区间的最后一个采样点和半开区间的右边界。
func means(series telemetry.MetricSeries, q telemetry.DataQuality) ([]float64, bool) {
	if q.MetricType == telemetry.MetricTypeHistogram {
		return nil, false
	}
	interval := q.SampleIntervalSeconds
	if interval == 0 {
		interval = 1
	}
	if interval < 1 || 15%interval != 0 {
		return nil, false
	}
	step := time.Duration(interval) * time.Second
	span := q.WindowEnd.Sub(q.WindowStart)
	count := int(span / bucketWidth)
	remainder := span % bucketWidth
	counter := q.MetricType == telemetry.MetricTypeCounter
	if !counter && remainder+step == bucketWidth {
		count++
	}
	perBucket := 15 / interval
	if len(series.Points)/perBucket < history || count > len(series.Points)+history {
		return nil, false
	}
	complete := remainder == 0 || remainder+step == bucketWidth
	if counter {
		complete = remainder == 0 && q.ResetCount == 0
		series.Points = counterRates(series.Points, step)
	}
	buckets := make([]bucket, count)
	for _, point := range series.Points {
		offset := point.Timestamp.Sub(q.WindowStart)
		if offset < 0 || offset > span {
			complete = false
			continue
		}
		index := int(offset / bucketWidth)
		if index >= count {
			continue
		}
		b := &buckets[index]
		bit := uint16(1) << (offset % bucketWidth / step)
		if !finite(point.Value) || offset%step != 0 || b.mask&bit != 0 {
			b.bad = true
			continue
		}
		b.mask |= bit
		b.sum += point.Value
	}
	values := make([]float64, count)
	for i, b := range buckets {
		if b.bad || !finite(b.sum) || b.mask != (1<<perBucket)-1 {
			complete = false
			values[i] = math.NaN()
			continue
		}
		values[i] = b.sum / float64(perBucket)
	}
	return values, complete
}

func median(values [history]float64) float64 {
	slices.Sort(values[:])
	return values[3]/2 + values[4]/2
}

func scanSeries(series telemetry.MetricSeries, q telemetry.DataQuality, cfg Config) (Candidate, bool, bool) {
	c := Candidate{
		Service:     strings.TrimSpace(series.Metric["service"]),
		Metric:      strings.TrimSpace(series.Metric["__name__"]),
		QueryDigest: q.QueryDigest,
	}
	values, complete := means(series, q)
	if c.Service == "" || c.Metric == "" || len(values)-history < cfg.Persistence {
		return c, false, false
	}
	base := [history]float64(values)
	c.Baseline = median(base)
	for i, value := range base {
		if !finite(value) {
			return c, false, false
		}
		base[i] = math.Abs(value - c.Baseline)
	}
	scale := max(1.4826*median(base), 0.05*math.Abs(c.Baseline))
	if c.Baseline == 0 {
		suffix := c.Metric[strings.LastIndexByte(c.Metric, '_')+1:]
		kind, _, _ := strings.Cut(suffix, "-")
		floor, ok := cfg.Floors[kind]
		if !ok {
			floor = 1
			c.FloorFallback = true
		}
		scale = max(scale, floor)
	}
	if scale <= 0 || !finite(scale) {
		return c, false, false
	}
	valid := false
	run := 0
	scores := make([]float64, cfg.Persistence)
	for i := history; i < len(values); i++ {
		score := (values[i] - c.Baseline) / scale
		if !finite(score) {
			run = 0
			complete = false
			continue
		}
		scores[run%cfg.Persistence] = max(0, score)
		run++
		if run < cfg.Persistence {
			continue
		}
		valid = true
		peak := slices.Min(scores)
		if peak > cfg.Threshold && c.Onset.IsZero() {
			c.Onset = q.WindowStart.Add(time.Duration(i-cfg.Persistence+1) * bucketWidth)
			c.TriggeredAt = q.WindowStart.Add(time.Duration(i+1) * bucketWidth)
		}
		if peak > c.Score {
			c.Score = peak
			c.PeakAt = q.WindowStart.Add(time.Duration(i+1) * bucketWidth)
			c.Current = values[i]
		}
	}
	return c, complete, valid
}
