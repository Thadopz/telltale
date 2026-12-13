package budget

const (
	DefaultToolOutputTokens = 2000
	ToolSigningReserve      = 400
)

func EstimateTextTokens(text string) int {
	var ascii, nonASCII int
	for _, character := range text {
		if character < 128 {
			ascii++
		} else {
			nonASCII++
		}
	}
	return (ascii+3)/4 + nonASCII
}
