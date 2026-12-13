package mem

import "github.com/Thadopz/telltale/internal/env/evidence/redaction"

const RedactionVersion = redaction.RedactionVersion

func RedactToolPayload(value any) any {
	return redaction.RedactToolPayload(value)
}

func RedactKnowledgePayload(value any) any {
	return redaction.RedactKnowledgePayload(value)
}

func RedactKnowledgeFields(fields map[string]any) map[string]any {
	return redaction.RedactKnowledgeFields(fields)
}

func redactToolInput(raw string) string {
	return redactJSON(raw)
}

func redactToolOutput(raw string) string {
	return redaction.ToolOutput(raw)
}

func redactJSON(raw string) string {
	return redaction.JSON(raw)
}

func redactText(text string) string {
	return redaction.Text(text)
}
