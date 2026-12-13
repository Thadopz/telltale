package runtime

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strings"

	"github.com/Thadopz/telltale/internal/consolidation"
	"github.com/Thadopz/telltale/internal/env/knowledge/documentpolicy"
	"github.com/Thadopz/telltale/internal/env/knowledge/vectorstore"
	knowledgepipeline "github.com/Thadopz/telltale/internal/knowledgeindex/pipeline"
	"github.com/Thadopz/telltale/internal/storage"
	"github.com/cloudwego/eino/components/document"
	"github.com/gogf/gf/v2/frame/g"
)

// NewConsolidation also serves standalone consolidation commands, which only need SQLite.
func NewConsolidation(ctx context.Context) (*consolidation.Engine, error) {
	config, err := consolidation.Configured(ctx)
	if err != nil {
		return nil, err
	}
	if err := storage.Initialize(ctx); err != nil {
		return nil, err
	}
	var synthesizer consolidation.Synthesizer = consolidation.StatisticalSynthesizer{}
	if config.Mode != consolidation.Off && config.UseQuickModel {
		configured, err := consolidationModelConfigured(ctx)
		if err != nil {
			return nil, err
		}
		if configured {
			synthesizer, err = consolidation.NewQuickSynthesizer(ctx)
			if err != nil {
				return nil, err
			}
		}
	}
	var index consolidation.IndexDocuments
	if config.Mode == consolidation.Active {
		index = indexConsolidationDocuments
	}
	return consolidation.NewEngine(consolidation.NewStore(g.DB()), config, synthesizer, index)
}

func consolidationModelConfigured(ctx context.Context) (bool, error) {
	for _, key := range []string{"model", "base_url", "api_key"} {
		value, err := g.Cfg().Get(ctx, "quick_chat_model."+key, "")
		if err != nil {
			return false, err
		}
		configured := strings.TrimSpace(value.String())
		if configured == "" || strings.HasPrefix(configured, "YOUR_") || (key == "model" && configured == "FAST_CHAT_MODEL") {
			return false, nil
		}
	}
	return true, nil
}

func indexConsolidationDocuments(ctx context.Context, paths []string) error {
	// Publication supplies the replacement first, followed by any superseded source.
	for _, path := range paths[1:] {
		file, err := os.Open(path + ".meta.json")
		if err != nil {
			return err
		}
		policy, err := documentpolicy.Decode(file)
		closeErr := file.Close()
		if err := errors.Join(err, closeErr); err != nil {
			return err
		}
		if _, err := vectorstore.UpdateKnowledgePolicy(ctx, path, policy); err != nil && !errors.Is(err, vectorstore.ErrKnowledgeSourceNotIndexed) {
			return err
		}
	}
	runner, err := knowledgepipeline.BuildKnowledgeIndexing(ctx)
	if err != nil {
		return err
	}
	if _, err := runner.Invoke(ctx, document.Source{URI: paths[0]}); err != nil {
		return fmt.Errorf("index consolidated document %q: %w", paths[0], err)
	}
	return nil
}
