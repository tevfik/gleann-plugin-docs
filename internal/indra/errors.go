package indra

import "errors"

// ErrOrderLimit marks a page with more lines than the order stage takes and no
// local order model to read it with: the page, not the service, is the
// problem. Its text is the prefix of the message.
var ErrOrderLimit = errors.New("indra order")
