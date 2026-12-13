package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"

	"github.com/Thadopz/telltale/internal/env/knowledge/documentpolicy"
	"github.com/Thadopz/telltale/internal/env/knowledge/vectorstore"
	"github.com/Thadopz/telltale/internal/storage"
	"github.com/gogf/gf/v2/frame/g"
	"github.com/gogf/gf/v2/os/gcfg"
)

func TestConsolidationIndexCallbackUpdatesSupersededPolicyBeforeNewIndex(t *testing.T) {
	ctx := t.Context()
	root := filepath.Join("..", "..", "temp")
	if err := os.MkdirAll(root, 0o755); err != nil {
		t.Fatal(err)
	}
	dir, err := os.MkdirTemp(root, "consolidation-index-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.RemoveAll(dir); err != nil {
			t.Error(err)
		}
	})
	t.Setenv("SUPERBIZ_SQLITE_PATH", filepath.Join(dir, "index.db"))
	previous := g.Cfg().GetAdapter()
	adapter, err := gcfg.NewAdapterContent(`{"knowledge_index":{"contextual_enabled":false}}`)
	if err != nil {
		t.Fatal(err)
	}
	g.Cfg().SetAdapter(adapter)
	t.Cleanup(func() { g.Cfg().SetAdapter(previous) })
	if err := storage.Initialize(ctx); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := g.DB().Close(context.WithoutCancel(ctx)); err != nil {
			t.Error(err)
		}
	})
	old := filepath.Join(dir, "previous.md")
	if err := os.WriteFile(old, []byte("# Previous runbook\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	const previousText = "Previous runbook"
	metadata, err := json.Marshal(map[string]any{"_source": old})
	if err != nil {
		t.Fatal(err)
	}
	if err := vectorstore.UpsertKnowledgeDocuments(ctx, []string{"previous"}, []string{previousText}, []string{string(metadata)}, [][]float32{{1, 0}}); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(old+".meta.json", []byte(`{"state":"deprecated","superseded_by":"next.md"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := indexConsolidationDocuments(ctx, []string{filepath.Join(dir, "next.md"), old}); err == nil {
		t.Fatal("new document indexing unexpectedly succeeded with a missing document and no embedding configuration")
	}
	docs, err := vectorstore.KnowledgeBySource(ctx, old)
	if err != nil || len(docs) != 1 || docs[0].Content != previousText {
		t.Fatalf("previous source was removed or rewritten: %+v, %v", docs, err)
	}
	policy, err := documentpolicy.FromMetadata(docs[0].MetaData)
	if err != nil || policy.State != "deprecated" || policy.SupersededBy != "next.md" {
		t.Fatalf("previous source policy: %+v, %v", policy, err)
	}
}
