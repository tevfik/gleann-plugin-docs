package engine

import "encoding/xml"

// altContent follows mc:AlternateContent elements, which hold the same content
// twice: a Choice for readers that know a newer feature and a Fallback for the
// others (a text box, for example). The Fallback is skipped when the Choice gave
// text or a picture, so that nothing is extracted twice.
type altContent struct {
	open []int // per open element: seen when it started
	seen int   // pieces of content read so far
}

// found notes that text or a picture was read.
func (a *altContent) found() { a.seen++ }

// start handles a start element; true means it was a Fallback without use and
// has been skipped together with its end element.
func (a *altContent) start(dec *xml.Decoder, name string) (skipped bool, err error) {
	switch name {
	case "AlternateContent":
		a.open = append(a.open, a.seen)
	case "Fallback":
		if n := len(a.open); n > 0 && a.seen > a.open[n-1] {
			return true, dec.Skip()
		}
	}
	return false, nil
}

func (a *altContent) end(name string) {
	if name == "AlternateContent" && len(a.open) > 0 {
		a.open = a.open[:len(a.open)-1]
	}
}
