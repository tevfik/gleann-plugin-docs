package indra

import "testing"

// The skew search on a letter-size page at 200 dpi (1700 x 2200) of text lines.
func BenchmarkEstimateSkew(b *testing.B) {
	lines := make([]string, 0, 60)
	for len(lines) < 60 {
		lines = append(lines, pageLines...)
	}
	g := RotatePage(textPage(1700, 2200, 150, 200, lines), 1.5)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		EstimateSkew(g)
	}
}

// The page turn alone, same page.
func BenchmarkRotatePage(b *testing.B) {
	g := textPage(1700, 2200, 150, 200, pageLines)
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		RotatePage(g, 1.5)
	}
}
