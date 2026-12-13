package telemetry

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

type MetricSemantic struct {
	Type        MetricType `json:"type"`
	Unit        string     `json:"unit"`
	Description string     `json:"description"`
	Layer       string     `json:"layer"`
}

type DescribeMetricsRequest struct {
	Query   Query    `json:"query"`
	Metrics []string `json:"metrics"`
}

type MetricDescription struct {
	MetricSemantic
	Name        string   `json:"name"`
	Calculation string   `json:"calculation"`
	Source      string   `json:"source"`
	Limitations []string `json:"limitations"`
}

type MetricDescriptions struct {
	Status   QueryStatus         `json:"status"`
	Quality  DataQuality         `json:"quality"`
	Records  []MetricDescription `json:"records"`
	Warnings []string            `json:"warnings,omitempty"`
}

func (s *Service) DescribeMetrics(ctx context.Context, req DescribeMetricsRequest) (MetricDescriptions, error) {
	failed := MetricDescriptions{Status: StatusFailed}
	q := req.Query
	if len(req.Metrics) < 1 || len(req.Metrics) > 8 || q.Metric != "" {
		return failed, fmt.Errorf("specify 1 to 8 distinct exact names in metrics only")
	}
	window, err := ValidateRange(q.Start, q.End, &q.Limit, q.Keyword, q.Operation)
	if err != nil {
		return failed, err
	}
	sources, err := s.sourcesLoader(ctx)
	if err != nil {
		return failed, err
	}
	src, err := ResolveSource(ctx, sources, q.Source, q.Service, q.Environment, q.Instance, KindPrometheus)
	if err != nil {
		return failed, err
	}
	if src.Kind == KindReplay && len(q.Labels) != 0 {
		return failed, fmt.Errorf("replay does not support label filters")
	}
	for i, name := range req.Metrics {
		if name == "" || strings.TrimSpace(name) != name || !utf8.ValidString(name) ||
			strings.IndexFunc(name, unicode.IsControl) >= 0 || slices.Contains(req.Metrics[:i], name) ||
			(src.Kind != KindReplay && !MetricNamePattern.MatchString(name)) {
			return failed, fmt.Errorf("invalid or duplicate metric name")
		}
	}
	provider, err := s.providerFor(src.Kind)
	if err != nil {
		return failed, err
	}
	out := MetricDescriptions{
		Status:  StatusOK,
		Records: make([]MetricDescription, 0, len(req.Metrics)),
		Quality: DataQuality{
			SourceID:    q.Source,
			QueryDigest: QueryDigest(req),
			WindowStart: window.Start,
			WindowEnd:   window.End,
		},
	}
	// 整批共用同一份已授权的数据源快照，逐个向后端核验名称，不复用发现缓存。
	q.Limit = 1
	for _, name := range req.Metrics {
		q.Metric = name
		found, err := provider.DiscoverMetrics(ctx, src, MetricDiscoverRequest{
			Query: q,
			Mode:  "names",
		})
		if err != nil {
			return failed, err
		}
		switch found.Status {
		case StatusOK, StatusPartial, StatusEmpty:
		default:
			return failed, fmt.Errorf("metric discovery failed: %s", found.Status)
		}
		if found.Quality.Truncated || found.Status == StatusPartial || len(found.Warnings) > 0 {
			out.Status = StatusPartial
			out.Quality.Truncated = true
			out.Quality.TruncationReason = "metric discovery incomplete"
		}
		if found.Status == StatusEmpty || !slices.Contains(found.Records, name) {
			continue
		}
		out.Records = append(out.Records, ResolveMetricDescription(src, name))
	}
	out.Quality.SampleCount = len(out.Records)
	if out.Quality.Truncated {
		out.Warnings = append(out.Warnings, out.Quality.TruncationReason)
	}
	if len(out.Records) != len(req.Metrics) {
		out.Warnings = append(out.Warnings, "some requested names were not discovered in scope")
		if len(out.Records) == 0 && !out.Quality.Truncated {
			out.Status = StatusEmpty
		} else {
			out.Status = StatusPartial
		}
	}
	return out, nil
}

var builtinMetrics = map[string]MetricSemantic{
	"node_network_receive_bytes_total":     {MetricTypeCounter, "bytes", "网卡累计接收字节数", "network"},
	"node_network_transmit_bytes_total":    {MetricTypeCounter, "bytes", "网卡累计发送字节数", "network"},
	"node_network_receive_packets_total":   {MetricTypeCounter, "packets", "网卡累计接收包数", "network"},
	"node_network_transmit_packets_total":  {MetricTypeCounter, "packets", "网卡累计发送包数", "network"},
	"node_network_receive_drop_total":      {MetricTypeCounter, "packets", "网卡累计接收丢包数", "network"},
	"node_network_transmit_drop_total":     {MetricTypeCounter, "packets", "网卡累计发送丢包数", "network"},
	"node_network_receive_errs_total":      {MetricTypeCounter, "errors", "网卡累计接收错误数", "network"},
	"node_network_transmit_errs_total":     {MetricTypeCounter, "errors", "网卡累计发送错误数", "network"},
	"node_netstat_Tcp_RetransSegs":         {MetricTypeCounter, "segments", "主机累计重传 TCP 段数", "network"},
	"node_cpu_seconds_total":               {MetricTypeCounter, "seconds", "每个逻辑 CPU 在各模式下的累计时间", "cpu"},
	"node_load1":                           {MetricTypeGauge, "tasks", "主机一分钟平均负载", "cpu"},
	"node_memory_MemAvailable_bytes":       {MetricTypeGauge, "bytes", "主机估算可用内存", "memory"},
	"node_memory_MemFree_bytes":            {MetricTypeGauge, "bytes", "主机空闲内存", "memory"},
	"node_memory_MemTotal_bytes":           {MetricTypeGauge, "bytes", "主机总内存", "memory"},
	"node_disk_read_bytes_total":           {MetricTypeCounter, "bytes", "块设备累计读取字节数", "disk"},
	"node_disk_written_bytes_total":        {MetricTypeCounter, "bytes", "块设备累计写入字节数", "disk"},
	"node_disk_io_time_seconds_total":      {MetricTypeCounter, "seconds", "块设备累计执行 I/O 的时间", "disk"},
	"node_disk_reads_completed_total":      {MetricTypeCounter, "operations", "块设备累计完成的读操作数", "disk"},
	"node_disk_writes_completed_total":     {MetricTypeCounter, "operations", "块设备累计完成的写操作数", "disk"},
	"node_filesystem_avail_bytes":          {MetricTypeGauge, "bytes", "文件系统对普通用户可用的空间", "disk"},
	"node_filesystem_size_bytes":           {MetricTypeGauge, "bytes", "文件系统总容量", "disk"},
	"process_cpu_seconds_total":            {MetricTypeCounter, "seconds", "进程累计消耗的 CPU 时间", "process"},
	"process_resident_memory_bytes":        {MetricTypeGauge, "bytes", "进程常驻内存", "process"},
	"http_requests_total":                  {MetricTypeCounter, "requests", "累计 HTTP 请求数", "application"},
	"http_request_duration_seconds_bucket": {MetricTypeHistogram, "requests", "耗时不超过 le 秒的累计 HTTP 请求数", "application"},
	"http_request_duration_seconds_sum":    {MetricTypeHistogram, "seconds", "HTTP 请求耗时总和", "application"},
	"http_request_duration_seconds_count":  {MetricTypeCounter, "requests", "已记录耗时的 HTTP 请求总数", "application"},
}

func inferSemantic(name string) MetricSemantic {
	var m MetricSemantic
	switch {
	case strings.HasSuffix(name, "_total"), strings.HasSuffix(name, "_count"):
		m.Type = MetricTypeCounter
	case strings.HasSuffix(name, "_bucket"), strings.HasSuffix(name, "_sum"):
		m.Type = MetricTypeHistogram
	}
	base := strings.TrimSuffix(strings.TrimSuffix(name, "_total"), "_sum")
	for _, unit := range []string{"seconds", "milliseconds", "bytes", "ratio", "percent"} {
		if strings.HasSuffix(base, "_"+unit) {
			m.Unit = unit
			break
		}
	}
	return m
}

// ResolveMetricDescription 只解析名称。向调用方披露前必须验证该指标在授权范围内可见。
func ResolveMetricDescription(src SourceConfig, name string) MetricDescription {
	d := MetricDescription{Name: name, Source: "unknown"}
	if m, ok := src.MetricSemantics[name]; ok {
		d.MetricSemantic, d.Source = m, "configured"
	} else if m, ok := builtinMetrics[name]; ok {
		d.MetricSemantic, d.Source = m, "builtin"
		d.Limitations = append(d.Limitations, "按常见采集器定义解释，同名自定义指标可能不同。")
	} else if m := inferSemantic(name); m != (MetricSemantic{}) {
		d.MetricSemantic, d.Source = m, "inferred"
		d.Limitations = append(d.Limitations, "仅根据名称后缀推断，计算前需确认采集定义。")
	}
	if d.Description == "" {
		d.Description = "unknown"
	}
	if d.Layer == "" {
		d.Layer = "unknown"
	}
	if d.Unit == "" {
		d.Unit = "unknown"
	}
	switch d.Type {
	case MetricTypeCounter:
		d.Calculation = "按序列处理计数器重置，计算每秒速率或窗口增量后再汇总。"
	case MetricTypeGauge:
		d.Calculation = "比较观测值、窗口均值或峰值，保留原单位。"
	case MetricTypeHistogram:
		if strings.HasSuffix(name, "_sum") {
			d.Calculation = "非负观测的窗口增量除以对应 _count 增量可得均值，分母须大于零。"
		} else {
			d.Calculation = "经典直方图按桶计算速率，保留 le 聚合后估算分位数。"
		}
	default:
		d.Type = MetricTypeUnknown
		d.Calculation = "先核实采集定义，暂不计算速率或推断比例。"
	}
	if src.Kind == KindReplay {
		d.Limitations = append(d.Limitations, "回放仅验证案例中该服务的列名，不能证明窗口内有样本。")
	} else {
		d.Limitations = append(d.Limitations, "名称可见不能证明窗口内有样本。")
	}
	return d
}
