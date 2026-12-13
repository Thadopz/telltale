package vectorstore

type Document struct {
	ID       string
	Content  string
	MetaData map[string]any
	Score    float64
}
