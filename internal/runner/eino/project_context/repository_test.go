package project_context

import (
	"os"
	"path/filepath"
	"testing"
	"unicode/utf8"

	"gopkg.in/yaml.v3"
)

func TestRepositoryContextFitsConfiguredBudget(t *testing.T) {
	root := filepath.Join("..", "..", "..", "..")
	raw, err := os.ReadFile(filepath.Join(root, "manifest", "config", "config.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var cfg struct {
		Context struct {
			Enabled  bool   `yaml:"enabled"`
			Path     string `yaml:"path"`
			MaxChars int    `yaml:"max_chars"`
		} `yaml:"project_context"`
	}
	if err := yaml.Unmarshal(raw, &cfg); err != nil {
		t.Fatal(err)
	}
	c := cfg.Context
	if !c.Enabled || c.Path != DefaultPath || c.MaxChars != DefaultMaxChars {
		t.Fatalf("shipped context settings differ from loader defaults: %+v", c)
	}
	doc, err := LoadWithConfig(t.Context(), Config{
		Enabled:  true,
		Path:     filepath.Join(root, c.Path),
		MaxChars: c.MaxChars + 1,
	})
	if err != nil || doc == "" || utf8.RuneCountInString(doc) > c.MaxChars {
		t.Fatalf("%s missing, invalid or truncated at %d characters: %v", c.Path, c.MaxChars, err)
	}
}
