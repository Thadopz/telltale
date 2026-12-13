package telemetry

import (
	"context"
	"fmt"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/Thadopz/telltale/internal/authz"
)

const (
	MaxLabelsPerQuery   = 64
	MaxAlertMatchLabels = 8
	MaxLabelValueRunes  = 128
	MaxAlertResults     = 50
	MaxAlertDescRunes   = 1024
)

var (
	MetricNamePattern = regexp.MustCompile(`^[A-Za-z_:][A-Za-z0-9_:]*$`)
	LabelNamePattern  = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

func ValidateRange(startRaw string, endRaw string, limit *int, keyword string, operation string) (TimeRange, error) {
	start, e1 := time.Parse(time.RFC3339Nano, startRaw)
	end, e2 := time.Parse(time.RFC3339Nano, endRaw)
	if e1 != nil || e2 != nil || !end.After(start) || end.Sub(start) > 24*time.Hour {
		return TimeRange{}, fmt.Errorf("explicit RFC3339 start/end required, maximum 24 hours")
	}
	if limit != nil {
		if *limit == 0 {
			*limit = 20
		}
		if *limit < 1 || *limit > 100 {
			return TimeRange{}, fmt.Errorf("invalid query limit or filter size")
		}
	}
	if len(keyword) > 256 || len(operation) > 256 {
		return TimeRange{}, fmt.Errorf("invalid query limit or filter size")
	}
	return TimeRange{Start: start, End: end}, nil
}

func ResolveSource(ctx context.Context, sources map[string]SourceConfig, sourceID string, service string, environment string, instance string, expectedKind SourceKind) (SourceConfig, error) {
	s, ok := sources[sourceID]
	p := authz.PrincipalFromContext(ctx)
	permission := s.Services[service]
	if !ok || s.Tenant == "" || s.Tenant != p.TenantID || environment != s.Environment || permission == "" || p.UserID == "" {
		return SourceConfig{}, fmt.Errorf("source or requested scope unavailable to principal")
	}
	if expectedKind != "" && s.Kind != expectedKind {
		// Replay sources can serve metrics, logs, traces, and dependencies.
		if s.Kind != KindReplay {
			return SourceConfig{}, fmt.Errorf("source or requested scope unavailable to principal")
		}
	}

	basePermission := authz.PermLogsRead
	if expectedKind == KindPrometheus || s.Kind == KindPrometheus {
		basePermission = authz.PermMetricsRead
	}
	for _, required := range []authz.Permission{basePermission, s.Permission, permission} {
		if required == "" {
			continue
		}
		decision := authz.NewAuthorizer().Authorize(ctx, authz.ToolCall{
			Name:               "telemetry_source",
			Permission:         required,
			Risk:               authz.RiskReadOnly,
			AgentScope:         authz.AgentScopeFromContext(ctx),
			AllowedAgentScopes: []authz.AgentScope{authz.AgentScopeObservability},
		})
		if !decision.Allowed {
			return SourceConfig{}, fmt.Errorf("telemetry scope authorization denied")
		}
	}

	if s.Kind == KindReplay {
		if instance != "" {
			return SourceConfig{}, fmt.Errorf("replay does not have instance labels")
		}
		if strings.TrimSpace(s.ManifestPath) == "" {
			return SourceConfig{}, fmt.Errorf("replay telemetry source missing manifest_path")
		}
		return s, nil
	}

	u, err := url.Parse(s.URL)
	if err != nil || u.Host == "" || (u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		return SourceConfig{}, fmt.Errorf("invalid telemetry source URL")
	}
	for _, label := range []string{s.ServiceLabel, s.InstanceLabel, s.EnvironmentLabel} {
		if label != "" && !LabelNamePattern.MatchString(label) {
			return SourceConfig{}, fmt.Errorf("invalid telemetry scope label")
		}
	}
	if s.Kind != KindTempo && (s.ServiceLabel == "" || s.EnvironmentLabel == "" || (instance != "" && s.InstanceLabel == "")) {
		return SourceConfig{}, fmt.Errorf("scope label mapping missing")
	}
	return s, nil
}

func NormalizeLabelMap(raw map[string]string, maxLabels int) (map[string]string, error) {
	if len(raw) > maxLabels {
		return nil, fmt.Errorf("at most %d label filters are allowed", maxLabels)
	}
	out := make(map[string]string, len(raw))
	for k, v := range raw {
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if !LabelNamePattern.MatchString(key) {
			return nil, fmt.Errorf("invalid label name %q", k)
		}
		if val == "" || utf8.RuneCountInString(val) > MaxLabelValueRunes {
			return nil, fmt.Errorf("invalid label value for %q", key)
		}
		for _, r := range val {
			if unicode.IsControl(r) {
				return nil, fmt.Errorf("label %q contains control characters", key)
			}
		}
		out[key] = val
	}
	return out, nil
}

func BuildSelector(s SourceConfig, service string, environment string, instance string, labels map[string]string) (string, error) {
	if len(labels) > MaxLabelsPerQuery {
		return "", fmt.Errorf("at most %d indexed label filters allowed", MaxLabelsPerQuery)
	}
	normalized, err := NormalizeLabelMap(labels, MaxLabelsPerQuery)
	if err != nil {
		return "", err
	}
	for key, value := range map[string]string{
		s.ServiceLabel:     service,
		s.EnvironmentLabel: environment,
		s.InstanceLabel:    instance,
	} {
		if key == "" || value == "" {
			continue
		}
		if old, ok := normalized[key]; ok && old != value {
			return "", fmt.Errorf("label conflicts with authorized scope")
		}
		normalized[key] = value
	}
	keys := make([]string, 0, len(normalized))
	for key := range normalized {
		keys = append(keys, key)
	}
	slices.Sort(keys)
	parts := make([]string, 0, len(keys))
	for _, key := range keys {
		parts = append(parts, key+"="+strconv.Quote(normalized[key]))
	}
	return "{" + strings.Join(parts, ",") + "}", nil
}

func BoundedText(value string, maxRunes int) string {
	value = strings.TrimSpace(value)
	if maxRunes <= 0 || utf8.RuneCountInString(value) <= maxRunes {
		return value
	}
	runes := []rune(value)
	return string(runes[:maxRunes]) + "..."
}
