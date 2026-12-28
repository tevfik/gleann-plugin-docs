package docparser

import (
	"slices"
	"testing"
	"unicode/utf8"
)

// seenLine is a line as the decoder returns it: after a letter, a ^ means that its
// twin was seen (the page shows ı or İ), a ? that it was seen faintly.
func seenLine(s string) TextLine {
	var ln TextLine
	var text []rune
	for _, r := range s {
		switch r {
		case '^':
			ln.twin[len(ln.twin)-1] = -1.8
		case '?':
			ln.twin[len(ln.twin)-1] = -3.7
		default:
			text = append(text, r)
			odds := float32(0) // as for all letters that have no twin
			if r == 'i' || r == 'I' {
				odds = -5.5
			}
			ln.twin = append(ln.twin, odds)
		}
	}
	ln.Text = string(text)
	return ln
}

func TestReadTurkish(t *testing.T) {
	for _, c := range []struct{ name, read, want string }{
		{"dotless i", "yarati^ci^ bir yayi^n", "yaratıcı bir yayın"},
		{"harmony decides a faint one", "yari?m kesi?m yi^l yi^l", "yarım kesim yıl yıl"},
		{"capitals", "GENELLI^KLE PARTÍ yi^l yi^l", "GENELLİKLE PARTİ yıl yıl"},
		{"a suffix follows the name", "Ankara'ni?n Izmir'i?n yi^l yi^l", "Ankara'nın Izmir'in yıl yıl"},
		{"the other language of the page", "I?nventory list, yi^lli^k", "Inventory list, yıllık"},
		{"another language", "the spring in this village is mild, his winning ticket is still missing i^", "the spring in this village is mild, his winning ticket is still missing i"},
		{"a single letter is no evidence", "Yi^lmaz", "Yilmaz"},
	} {
		lines := []TextLine{seenLine(c.read)}
		readTurkish(lines)
		if lines[0].Text != c.want {
			t.Errorf("%s: read %q, want %q", c.name, lines[0].Text, c.want)
		}
	}
}

func TestReadTurkishLooksAtTheWholePage(t *testing.T) {
	a, b := []TextLine{seenLine("yi^l"), seenLine("ali^m")}, []TextLine{seenLine("sati^m")}
	readTurkish(a, b)
	if a[0].Text != "yıl" || a[1].Text != "alım" || b[0].Text != "satım" {
		t.Errorf("read %q %q %q", a[0].Text, a[1].Text, b[0].Text)
	}
}

func TestReadTurkishWithoutEvidence(t *testing.T) {
	lines := []TextLine{{Text: "ışık yılı"}, {}} // a line of an engine that keeps none
	readTurkish(lines)
	if lines[0].Text != "ışık yılı" {
		t.Errorf("read %q", lines[0].Text)
	}
}

func TestLostLettersArePutBack(t *testing.T) {
	dict := []string{"", "a", "i", "k", "r", "t", "ü", "ş", "ı"}
	type step map[string]float32
	sure := func(letter string) step { return step{letter: 0.99} }
	blank := func(letter string, p float32) step { return step{"": 1 - p, letter: p} }
	for _, c := range []struct {
		name, want string
		steps      []step
	}{
		{"ş", "üşü", []step{sure("ü"), blank("ş", 0.3), blank("ş", 0.4), sure("ü")}},
		{"ı at the end", "kı", []step{sure("k"), blank("ı", 0.1)}},
		{"at the start", "şar", []step{blank("ş", 0.1), sure("a"), sure("r")}},
		{"the edges of a letter that was read", "şa", []step{blank("ş", 0.3), sure("ş"), blank("ş", 0.4), sure("a")}},
		{"the edges of its twin", "ki", []step{sure("k"), blank("ı", 0.1), sure("i"), blank("ı", 0.1)}},
		{"next to nothing", "ük", []step{sure("ü"), blank("ş", 0.01), sure("k")}},
		{"nothing but blanks", "", []step{blank("ş", 0.3)}},
	} {
		probs := make([]float32, len(c.steps)*len(dict))
		for i, s := range c.steps {
			for letter, p := range s {
				probs[i*len(dict)+slices.Index(dict, letter)] = p
			}
		}
		ln := ctcGreedy(probs, len(c.steps), len(dict), dict)
		if ln.Text != c.want {
			t.Errorf("%s: read %q, want %q", c.name, ln.Text, c.want)
		}
		if n := utf8.RuneCountInString(ln.Text); len(ln.twin) != n {
			t.Errorf("%s: odds of %d letters, want %d", c.name, len(ln.twin), n)
		}
	}
}
