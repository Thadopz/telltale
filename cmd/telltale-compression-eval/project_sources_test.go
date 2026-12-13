package main

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestProjectDocumentSources(t *testing.T) {
	required := map[string][]string{
		"dev1":  {"事务", "保留该来源原有索引"},
		"dev2":  {"content", "runbook_rule", "_context_prefix"},
		"dev3":  {"30 分钟", "24 小时"},
		"dev4":  {"FTS5", "BM25", "余弦", "RRF"},
		"hold1": {"最近 30 分钟"},
		"hold2": {"证据缺口", "不能证明"},
		"hold3": {"重启", "独立审批", "明确批准"},
	}
	for _, c := range cases {
		terms, ok := required[c.ID]
		if !ok {
			continue
		}
		delete(required, c.ID)
		if c.Split == "holdout" && c.Source != "AGENT.md" {
			t.Errorf("%s must use the runtime diagnosis document", c.ID)
		}
		raw, err := os.ReadFile(filepath.Join("..", "..", c.Source))
		if err != nil {
			t.Fatal(err)
		}
		for _, term := range terms {
			if !strings.Contains(string(raw), term) {
				t.Errorf("%s: check source %s for missing topic %q", c.ID, c.Source, term)
			}
		}
	}
	if len(required) != 0 {
		t.Errorf("missing project cases: %v", required)
	}
}
