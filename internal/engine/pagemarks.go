package engine

import (
	"context"
	"strings"

	"github.com/tevfik/gleann-plugin-docs/internal/parser"
)

type pageMarksKey struct{}

// WithPageMarks asks the conversion of ctx to start each PDF page's text with its page mark (parser.PageMark), so
// that gleann can tell the page of each passage: the handler sets it when gleann sends X-Gleann-Page-Marks: 1.
func WithPageMarks(ctx context.Context) context.Context {
	return context.WithValue(ctx, pageMarksKey{}, true)
}

// PageMarksWanted reports whether ctx asks for page marks (WithPageMarks).
func PageMarksWanted(ctx context.Context) bool {
	v, _ := ctx.Value(pageMarksKey{}).(bool)
	return v
}

// markPages starts each page's text in pages (pages[i] is the text of page pageNo(i)) with its page mark when ctx
// asks for marks; a page without text gets none. The marks are charged to the output budget.
func markPages(ctx context.Context, ob *outBudget, pages []string, pageNo func(i int) int) error {
	if !PageMarksWanted(ctx) {
		return nil
	}
	for i, t := range pages {
		if strings.TrimSpace(t) == "" {
			continue
		}
		mark := parser.PageMark(pageNo(i)) + "\n\n"
		if err := chargeText(ob, mark); err != nil {
			return err
		}
		pages[i] = mark + t
	}
	return nil
}
