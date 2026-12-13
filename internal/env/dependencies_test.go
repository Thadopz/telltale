package env

import (
	"os/exec"
	"strings"
	"testing"
)

func TestEnvironmentDependencies(t *testing.T) {
	cmd := exec.CommandContext(t.Context(), "go", "list", "-deps", "-test", "./...")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("list environment dependencies: %v\n%s", err, output)
	}
	forbidden := []string{
		"github.com/cloudwego/eino",
		"github.com/Thadopz/telltale/internal/runner",
	}
	for path := range strings.FieldsSeq(string(output)) {
		for _, prefix := range forbidden {
			if path == prefix || strings.HasPrefix(path, prefix+"/") || strings.HasPrefix(path, prefix+"-ext/") {
				t.Errorf("environment dependency graph contains %s", path)
			}
		}
	}
}
