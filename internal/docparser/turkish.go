package docparser

import (
	"math"
	"slices"
	"unicode"
)

// The Latin recogniser is shy of ı, İ and ş: it reads "yaratıcı" as "yaratici" and
// "düşük" as "düük", which spoils every fifth word of a scanned Turkish page. It
// does see the letters. Where a page shows an i, ı gets a probability below 0.0005;
// where it shows an ı, about 0.01. The decoder puts back those that lost to the blank (ctcGreedy) and keeps the
// odds of the twins of i and I (TextLine.twin), with which readTurkish chooses again.

const (
	// unread is the probability above which a ş or ı that lost to the blank counts.
	unread = 0.03
	// twinRead is the log10 of the odds from which on ı is read for i, and İ for I.
	// The vowel before the letter adds or takes 1: vowel harmony.
	twinRead = -3
	// A page is Turkish when at least two of its i letters and one in turkishShare
	// have a twin with odds above twinSeen, or are dotless. Turkish pages have one
	// in three to six, those of other languages at most one in forty.
	twinSeen     = -2.5
	turkishShare = 12
)

// twins maps the classes of i and I to those of ı and İ.
func twins(dict []string) map[int]int {
	m := map[int]int{}
	for letter, twin := range map[string]string{"i": "ı", "I": "İ"} {
		if a, b := slices.Index(dict, letter), slices.Index(dict, twin); a >= 0 && b >= 0 {
			m[a] = b
		}
	}
	return m
}

// twinOdds is the log10 of the odds of twin against p.
func twinOdds(twin, p float32) float32 {
	return float32(math.Log10(max(float64(twin), 1e-7) / max(float64(p), 1e-7)))
}

// readTurkish corrects ı and İ in the lines of a page when it is a Turkish one.
func readTurkish(page ...[]TextLine) {
	lines := slices.Concat(page...)
	seen, letters := 0, 0
	for _, ln := range lines {
		for i, r := range []rune(ln.Text) {
			switch {
			case r == 'ı' || r == 'İ':
				seen++
				letters++
			case r == 'i' || r == 'I':
				if i < len(ln.twin) && ln.twin[i] > twinSeen {
					seen++
				}
				letters++
			}
		}
	}
	if seen < 2 || seen*turkishShare < letters {
		return
	}
	for _, lines := range page {
		for i := range lines {
			lines[i].Text = turkishText(lines[i])
		}
	}
}

// turkishText is the text of a line with its i letters chosen again.
func turkishText(ln TextLine) string {
	text := []rune(ln.Text)
	if len(ln.twin) != len(text) {
		return ln.Text
	}
	var harmony float32 // 1 after a back vowel, which calls for ı, -1 after a front one
	for i, r := range text {
		switch {
		case r == 'i' && ln.twin[i]+harmony > twinRead:
			text[i] = 'ı'
		case r == 'Í' || r == 'I' && ln.twin[i]-harmony > twinRead:
			text[i] = 'İ'
		}
		switch text[i] {
		case 'a', 'ı', 'o', 'u', 'A', 'I', 'O', 'U':
			harmony = 1
		case 'e', 'i', 'ö', 'ü', 'E', 'İ', 'Ö', 'Ü':
			harmony = -1
		case '\'', '’': // a suffix follows the vowels of its name
		default:
			if !unicode.IsLetter(r) {
				harmony = 0
			}
		}
	}
	return string(text)
}
