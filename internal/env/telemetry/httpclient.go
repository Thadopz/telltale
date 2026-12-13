package telemetry

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
)

const (
	DefaultMaxResponseBytes = 2 * 1024 * 1024
	DefaultTraceMaxBytes    = 32 * 1024 * 1024
)

func HTTPGetJSON(ctx context.Context, s SourceConfig, path string, values url.Values, out any, maxBytes int64) error {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxResponseBytes
	}
	rawURL := strings.TrimRight(s.URL, "/") + path
	if len(values) > 0 {
		rawURL += "?" + values.Encode()
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	if s.BackendTenant != "" {
		req.Header.Set("X-Scope-OrgID", s.BackendTenant)
	}
	if s.BearerEnv != "" {
		secret := os.Getenv(s.BearerEnv)
		if secret == "" {
			return fmt.Errorf("configured backend credential unavailable")
		}
		req.Header.Set("Authorization", "Bearer "+secret)
	}
	client := &http.Client{
		Timeout: 15 * time.Second,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
	res, err := client.Do(req)
	if err != nil {
		return fmt.Errorf("telemetry backend unavailable")
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return fmt.Errorf("telemetry backend HTTP %d", res.StatusCode)
	}
	b, err := io.ReadAll(io.LimitReader(res.Body, maxBytes+1))
	if err != nil || int64(len(b)) > maxBytes {
		return fmt.Errorf("telemetry response exceeds %d bytes or read failed; evidence unavailable", maxBytes)
	}
	if json.Unmarshal(b, out) != nil {
		return fmt.Errorf("invalid telemetry backend JSON")
	}
	return nil
}
