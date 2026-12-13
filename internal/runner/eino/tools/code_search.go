package tools

import (
	"context"
	"fmt"
	"strings"

	"github.com/Thadopz/telltale/internal/env/codeintel"
	"github.com/Thadopz/telltale/internal/env/evidence"
	"github.com/cloudwego/eino/components/tool"
	"github.com/cloudwego/eino/components/tool/utils"
)

type CodeSearchInput struct {
	Query     string `json:"query" jsonschema:"description=Exact code anchor such as an error code, route, symbol, SQL digest, or configuration key"`
	Mode      string `json:"mode,omitempty" jsonschema:"description=Search mode: exact, symbol, reference, or config"`
	PathScope string `json:"path_scope,omitempty" jsonschema:"description=Allowed scope: business, api, config, or migration"`
	Limit     int    `json:"limit,omitempty" jsonschema:"description=Maximum results, limited by server policy"`
	AnchorID  string `json:"anchor_id,omitempty" jsonschema:"description=Optional runtime evidence anchor id produced by a previous payment tool"`
}

type CodeReadInput struct {
	Handle string `json:"handle" jsonschema:"description=Opaque handle returned by code_search"`
	Mode   string `json:"mode,omitempty" jsonschema:"description=Read mode: match_context or enclosing_symbol"`
}

func NewCodeSearchTool(service *codeintel.Service) (tool.InvokableTool, error) {
	if service == nil {
		return nil, fmt.Errorf("code search service is nil")
	}
	return utils.InferOptionableTool(
		"code_search",
		"Search the fixed, sanitized card_service source snapshot using exact anchors. This returns bounded handles, not whole files.",
		func(ctx context.Context, input *CodeSearchInput, _ ...tool.Option) (string, error) {
			if input == nil {
				return marshalToolError(codeintel.ErrInvalidQuery, "code search input is required"), nil
			}
			result, err := service.SearchEvidence(ctx, codeintel.SearchRequest{
				Query:     input.Query,
				Mode:      codeintel.SearchMode(input.Mode),
				PathScope: codeintel.PathScope(input.PathScope),
				Limit:     input.Limit,
				AnchorID:  strings.TrimSpace(input.AnchorID),
			})
			if err != nil {
				return marshalToolError(err, "code search failed"), nil
			}
			return evidence.Marshal(result), nil
		})
}

func NewCodeReadTool(service *codeintel.Service) (tool.InvokableTool, error) {
	if service == nil {
		return nil, fmt.Errorf("code read service is nil")
	}
	return utils.InferOptionableTool(
		"code_read",
		"Read a bounded sanitized code snippet from a handle returned by code_search. Never accepts arbitrary paths.",
		func(ctx context.Context, input *CodeReadInput, _ ...tool.Option) (string, error) {
			if input == nil {
				return marshalToolError(codeintel.ErrHandleNotFound, "code read input is required"), nil
			}
			result, err := service.ReadEvidence(ctx, codeintel.ReadRequest{
				Handle: input.Handle,
				Mode:   input.Mode,
			})
			if err != nil {
				return marshalToolError(err, "code read failed"), nil
			}
			return evidence.Marshal(result), nil
		})
}
