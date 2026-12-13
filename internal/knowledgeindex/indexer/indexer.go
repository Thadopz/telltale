package indexer

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/Thadopz/telltale/internal/env/knowledge/vectorstore"
	"github.com/Thadopz/telltale/internal/knowledgeindex/embedder"
	"strings"
	"time"

	"github.com/cloudwego/eino/callbacks"
	"github.com/cloudwego/eino/components"
	"github.com/cloudwego/eino/components/embedding"
	einoindexer "github.com/cloudwego/eino/components/indexer"
	"github.com/cloudwego/eino/schema"
	"github.com/gogf/gf/v2/frame/g"
	"github.com/google/uuid"
)

type SQLiteVectorIndexer struct {
	embedding embedding.Embedder
}

func NewSQLiteIndexer(ctx context.Context) (einoindexer.Indexer, error) {
	embeddingModel, err := embedder.DoubaoEmbedding(ctx)
	if err != nil {
		return nil, err
	}
	return &SQLiteVectorIndexer{embedding: embeddingModel}, nil
}

func (i *SQLiteVectorIndexer) Store(ctx context.Context, docs []*schema.Document, opts ...einoindexer.Option) (ids []string, err error) {
	ctx = callbacks.EnsureRunInfo(ctx, i.GetType(), components.ComponentOfIndexer)
	ctx = callbacks.OnStart(ctx, &einoindexer.CallbackInput{Docs: docs})
	defer func() {
		if err != nil {
			callbacks.OnError(ctx, err)
		}
	}()
	if len(docs) == 0 {
		callbacks.OnEnd(ctx, &einoindexer.CallbackOutput{IDs: []string{}})
		return []string{}, nil
	}

	options := einoindexer.GetCommonOptions(&einoindexer.Options{Embedding: i.embedding}, opts...)
	if options.Embedding == nil {
		return nil, fmt.Errorf("knowledge embedding is not configured")
	}
	texts := make([]string, 0, len(docs))
	inputLimit, err := vectorstore.EmbeddingInputLimit(ctx)
	if err != nil {
		return nil, err
	}
	if docs[0] == nil {
		return nil, fmt.Errorf("knowledge document is nil")
	}
	source, ok := docs[0].MetaData["_source"].(string)
	if !ok || strings.TrimSpace(source) == "" {
		return nil, fmt.Errorf("knowledge source is required")
	}
	var nonempty []*schema.Document
	for _, doc := range docs {
		if doc == nil {
			return nil, fmt.Errorf("knowledge document is nil")
		}
		if doc.MetaData["_source"] != source {
			return nil, fmt.Errorf("knowledge indexing requires one source per invocation")
		}
		if strings.TrimSpace(doc.Content) == "" {
			continue
		}
		nonempty = append(nonempty, doc)
		texts = append(texts, vectorstore.RetrievalText(doc.Content, doc.MetaData))
		if len(texts[len(texts)-1]) > inputLimit {
			return nil, fmt.Errorf("knowledge embedding input exceeds conservative byte budget %d", inputLimit)
		}
	}
	docs = nonempty
	if len(docs) == 0 {
		return []string{}, vectorstore.ReplaceKnowledgeSource(ctx, source, nil, nil, nil, nil)
	}
	var vectors [][]float64
	for _, text := range texts {
		callCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
		batch, embedErr := options.Embedding.EmbedStrings(callCtx, []string{text})
		cancel()
		if embedErr != nil {
			return nil, fmt.Errorf("embed knowledge documents: %w", embedErr)
		}
		if len(batch) != 1 {
			return nil, fmt.Errorf("knowledge embedding count mismatch: expected=1 actual=%d", len(batch))
		}
		vectors = append(vectors, batch[0])
	}

	ids, contents, metadataBytes, denseVectors, err := prepareKnowledgeColumns(ctx, docs, vectors)
	if err != nil {
		return nil, err
	}
	metadata := make([]string, len(metadataBytes))
	for index, encoded := range metadataBytes {
		metadata[index] = string(encoded)
	}

	if err = vectorstore.ReplaceKnowledgeSource(ctx, source, ids, contents, metadata, denseVectors); err != nil {
		return nil, fmt.Errorf("store sqlite knowledge vectors: %w", err)
	}
	callbacks.OnEnd(ctx, &einoindexer.CallbackOutput{IDs: ids})
	return ids, nil
}

func (i *SQLiteVectorIndexer) GetType() string {
	return "SQLiteVectorIndexer"
}

func (i *SQLiteVectorIndexer) IsCallbacksEnabled() bool {
	return true
}

func prepareKnowledgeColumns(ctx context.Context, docs []*schema.Document, vectors [][]float64) ([]string, []string, [][]byte, [][]float32, error) {
	if len(docs) != len(vectors) {
		return nil, nil, nil, nil, fmt.Errorf("knowledge embedding count mismatch")
	}
	ids := make([]string, 0, len(docs))
	contents := make([]string, 0, len(docs))
	metadata := make([][]byte, 0, len(docs))
	denseVectors := make([][]float32, 0, len(docs))
	for index, doc := range docs {
		if doc == nil {
			return nil, nil, nil, nil, fmt.Errorf("knowledge document is nil")
		}
		id := doc.ID
		if id == "" {
			id = uuid.NewString()
		}
		if len(vectors[index]) == 0 {
			return nil, nil, nil, nil, fmt.Errorf("knowledge vector is empty")
		}
		if len(vectors[index]) != configuredVectorDimension(ctx) {
			return nil, nil, nil, nil, fmt.Errorf("knowledge vector dimension mismatch: configured=%d actual=%d", configuredVectorDimension(ctx), len(vectors[index]))
		}
		metadataJSON, err := json.Marshal(doc.MetaData)
		if err != nil {
			return nil, nil, nil, nil, fmt.Errorf("marshal knowledge metadata: %w", err)
		}
		vector := make([]float32, len(vectors[index]))
		for vectorIndex, value := range vectors[index] {
			vector[vectorIndex] = float32(value)
		}
		ids = append(ids, id)
		contents = append(contents, doc.Content)
		metadata = append(metadata, metadataJSON)
		denseVectors = append(denseVectors, vector)
	}
	return ids, contents, metadata, denseVectors, nil
}

func configuredVectorDimension(ctx context.Context) int {
	value, err := g.Cfg().Get(ctx, "embedding_model.dimension")
	if err == nil && value != nil && value.Int() > 0 {
		return value.Int()
	}
	return 2048
}
