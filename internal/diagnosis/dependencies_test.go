package diagnosis

import (
	"go/parser"
	"go/token"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
)

func TestDiagnosisAndRunnerContractsDoNotImportEino(t *testing.T) {
	forbidden := []string{
		"github.com/cloudwego/eino",
		"github.com/Thadopz/telltale/internal/runner/eino",
	}
	for _, directory := range []string{".", "../runner"} {
		files, err := filepath.Glob(filepath.Join(directory, "*.go"))
		if err != nil || len(files) == 0 {
			t.Fatalf("list Go files in %s: files=%v error=%v", directory, files, err)
		}
		for _, file := range files {
			source, err := parser.ParseFile(token.NewFileSet(), file, nil, parser.ImportsOnly)
			if err != nil {
				t.Fatalf("parse imports in %s: %v", file, err)
			}
			for _, spec := range source.Imports {
				path, err := strconv.Unquote(spec.Path.Value)
				if err != nil {
					t.Fatalf("read import in %s: %v", file, err)
				}
				for _, dependency := range forbidden {
					if path == dependency || strings.HasPrefix(path, dependency+"/") {
						t.Errorf("%s imports %s", file, path)
					}
				}
			}
		}
	}
}
