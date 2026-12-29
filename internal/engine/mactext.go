package engine

import (
	"regexp"
	"strings"
)

// PDFs typeset on old Macs often have fonts that do not say what their codes
// mean. Every PDF reader then takes the codes of Mac Roman for those of Windows,
// and "classification" comes out as "classiÞcation": no search finds it.
var (
	macFi    = regexp.MustCompile(`\p{Ll}Þ\p{Ll}`)
	macRoman = strings.NewReplacer("Þ", "fi", "ß", "fl", "Ð", "–", "Ñ", "—", "Ò", "“", "Ó", "”", "Ô", "‘", "Õ", "’")
)

// misreadMac reports whether the text of a document has Mac codes read as
// Windows ones: a capital Þ stands inside lower-case words. Icelandic has it only
// at the start of a word. Where ð or þ occur as well, they are the brackets and
// plus signs of formulas in another font.
func misreadMac(pages []string) bool {
	n := 0
	for _, p := range pages {
		if strings.ContainsAny(p, "ðþ") {
			return false
		}
		n += len(macFi.FindAllString(p, 3))
	}
	return n >= 3
}

// fixMac puts the right characters into the words of a page (see misreadMac).
func (pg bboxPage) fixMac() {
	for _, b := range pg.Blocks {
		for _, l := range b.Lines {
			for i := range l.Words {
				l.Words[i].Text = macRoman.Replace(l.Words[i].Text)
			}
		}
	}
}
