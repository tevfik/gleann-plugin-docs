//go:build anydoc

package engine

/*
#cgo CFLAGS: -I${SRCDIR}/../../ext/anydoc/include -O3
#cgo linux LDFLAGS: ${SRCDIR}/../../ext/anydoc/target/release/libanydoc_ffi.a -lpthread -ldl -lm
#cgo darwin LDFLAGS: ${SRCDIR}/../../ext/anydoc/target/release/libanydoc_ffi.a -lpthread -ldl -lm
#cgo windows LDFLAGS: ${SRCDIR}/../../ext/anydoc/target/release/libanydoc_ffi.a -lws2_32 -luserenv -lbcrypt
#include "anydoc.h"
#include <stdlib.h>
*/
import "C"
import (
	"fmt"
	"io"
	"os"
	"runtime"
	"unsafe"
)

// AnyDocEmbedded reports that anydoc is linked into this binary.
const AnyDocEmbedded = true

// anyDocCommand runs this binary again as the converter. anydoc parses
// untrusted files: in a process of its own a crash, a hang or a memory blow-up
// costs one conversion, not the server.
func anyDocCommand(_ func(string) (string, error), path string) []string {
	self := "/proc/self/exe" // stays valid when `update` replaced the file
	if runtime.GOOS != "linux" {
		var err error
		if self, err = os.Executable(); err != nil {
			return nil
		}
	}
	return []string{self, AnyDocChildCommand, path}
}

// RunAnyDocChild converts one file and writes the Markdown to w. It is the
// body of the AnyDocChildCommand process and must not be called in the server.
func RunAnyDocChild(path string, w io.Writer) error {
	cPath := C.CString(path)
	defer C.free(unsafe.Pointer(cPath))
	res := C.anydoc_convert(cPath)
	if res == nil {
		return fmt.Errorf("anydoc cannot read the file")
	}
	defer C.anydoc_free(res)
	_, err := io.WriteString(w, C.GoString(res))
	return err
}
