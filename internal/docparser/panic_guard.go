package docparser

import (
	"fmt"
	"log"
	"runtime/debug"
)

// RecoverInto turns a panic in a worker goroutine into an error in *err, so a bad page or picture fails its own
// document instead of stopping the whole plugin: a panic in a goroutine is not caught by net/http and ends the
// process, with every other conversion in flight. Use as the first deferred call: defer RecoverInto(&errs[i]).
func RecoverInto(err *error) {
	if r := recover(); r != nil { // recover works only when called by the deferred function itself
		*err = panicError(r)
	}
}

// panicError logs a recovered panic with its stack and returns it as an error.
func panicError(r any) error {
	log.Printf("[docparser] internal error (panic): %v\n%s", r, debug.Stack())
	return fmt.Errorf("internal error (panic): %v", r)
}
