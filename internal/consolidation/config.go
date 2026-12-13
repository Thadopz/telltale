package consolidation

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/Thadopz/telltale/internal/appconfig"
	"github.com/gogf/gf/v2/frame/g"
)

type Mode string

const (
	Off    Mode = "off"
	Shadow Mode = "shadow"
	Active Mode = "active"
)

type Config struct {
	Mode              Mode
	Interval          time.Duration
	MinNewIncidents   int
	MaxBatchIncidents int
	DefaultTTL        time.Duration
	DocumentDir       string
	UseQuickModel     bool
}

func DefaultConfig() Config {
	return Config{
		Mode:              Shadow,
		Interval:          6 * time.Hour,
		MinNewIncidents:   3,
		MaxBatchIncidents: 20,
		DefaultTTL:        720 * time.Hour,
		DocumentDir:       "data/docs",
	}
}

func Configured(ctx context.Context) (Config, error) {
	config := DefaultConfig()
	var settings struct {
		Mode              *Mode   `json:"mode"`
		Interval          *string `json:"interval"`
		MinNewIncidents   *int    `json:"min_new_incidents"`
		MaxBatchIncidents *int    `json:"max_batch_incidents"`
		DefaultTTL        *string `json:"default_ttl"`
		UseQuickModel     bool    `json:"use_quick_model"`
	}
	value, err := g.Cfg().Get(ctx, "consolidation")
	if err != nil {
		return Config{}, err
	}
	if value != nil {
		if err := value.Struct(&settings); err != nil {
			return Config{}, fmt.Errorf("read consolidation configuration: %w", err)
		}
	}
	if settings.Mode != nil {
		config.Mode = *settings.Mode
	}
	if settings.MinNewIncidents != nil {
		config.MinNewIncidents = *settings.MinNewIncidents
	}
	if settings.MaxBatchIncidents != nil {
		config.MaxBatchIncidents = *settings.MaxBatchIncidents
	}
	config.UseQuickModel = settings.UseQuickModel
	for _, duration := range []struct {
		name   string
		value  *string
		target *time.Duration
	}{
		{"interval", settings.Interval, &config.Interval},
		{"default_ttl", settings.DefaultTTL, &config.DefaultTTL},
	} {
		if duration.value != nil {
			parsed, err := time.ParseDuration(*duration.value)
			if err != nil {
				return Config{}, fmt.Errorf("consolidation.%s: %w", duration.name, err)
			}
			*duration.target = parsed
		}
	}
	config.DocumentDir = appconfig.FileDirectory(ctx)
	return config, config.validate()
}

func (c Config) validate() error {
	switch c.Mode {
	case Off, Shadow, Active:
	default:
		return fmt.Errorf("invalid consolidation mode %q", c.Mode)
	}
	if c.Interval <= 0 || c.DefaultTTL <= 0 || c.MinNewIncidents < 1 || c.MaxBatchIncidents < c.MinNewIncidents {
		return fmt.Errorf("consolidation requires positive durations and 1 <= min_new_incidents <= max_batch_incidents")
	}
	if c.Mode == Active && strings.TrimSpace(c.DocumentDir) == "" {
		return fmt.Errorf("active consolidation requires a document directory")
	}
	return nil
}
