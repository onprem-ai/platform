package ladder

import (
	"math/rand/v2"
	"strings"
)

// randomWords is a prompt of n random lowercase words of 3 to 10 letters.
// Not natural words: every tokenizer splits such strings into similar
// byte-level pieces, so the tokens per word of one model change little from
// prompt to prompt, and the calibration's ratio holds for every request.
func randomWords(n int) string {
	var builder strings.Builder
	for index := range n {
		if index > 0 {
			builder.WriteByte(' ')
		}
		for range 3 + rand.IntN(8) {
			builder.WriteByte(byte('a' + rand.IntN(26)))
		}
	}
	return builder.String()
}
