package engine

import (
	"context"
	"strings"
	"sync/atomic"

	"github.com/tevfik/gleann-plugin-docs/internal/parser"
)

type pageMarksKey struct{}

// WithPageMarks asks the conversion of ctx to start each PDF page's text with its page mark (parser.PageMark), so
// that gleann can tell the page of each passage: the handler sets it when gleann sends X-Gleann-Page-Marks: 1.
func WithPageMarks(ctx context.Context) context.Context {
	return context.WithValue(ctx, pageMarksKey{}, new(atomic.Bool))
}

// PageMarksWanted reports whether ctx asks for page marks (WithPageMarks).
func PageMarksWanted(ctx context.Context) bool {
	return ctx.Value(pageMarksKey{}) != nil
}

// notePageMarks records in ctx that the text of the conversion has page marks.
func notePageMarks(ctx context.Context) {
	if v, ok := ctx.Value(pageMarksKey{}).(*atomic.Bool); ok {
		v.Store(true)
	}
}

// PageMarksWritten reports whether the finished conversion of ctx wrote page marks: only then is a line that reads
// like one a mark, and not text of the document (a DOCX has no pages to mark).
func PageMarksWritten(ctx context.Context) bool {
	v, ok := ctx.Value(pageMarksKey{}).(*atomic.Bool)
	return ok && v.Load()
}

// markPages starts each page's text in pages (pages[i] is the text of page pageNo(i)) with its page mark when ctx
// asks for marks; a page without text gets none. A line of a page's own text that reads like a mark is escaped
// (parser.EscapePageMarks). What is added is charged to the output budget.
func markPages(ctx context.Context, ob *outBudget, pages []string, pageNo func(i int) int) error {
	if !PageMarksWanted(ctx) {
		return nil
	}
	for i, t := range pages {
		if strings.TrimSpace(t) == "" {
			continue
		}
		marked := parser.PageMark(pageNo(i)) + "\n\n" + parser.EscapePageMarks(t)
		if err := ob.take(len(marked) - len(t)); err != nil {
			return err
		}
		pages[i] = marked
		notePageMarks(ctx)
	}
	return nil
}
