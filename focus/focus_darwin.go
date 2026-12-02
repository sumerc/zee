package focus

/*
#cgo LDFLAGS: -framework AppKit
#include <stdlib.h>

void zeeFrontmost(char **name, char **bundleID);
*/
import "C"

import "unsafe"

func frontmost() App {
	var name, bid *C.char
	C.zeeFrontmost(&name, &bid)
	defer C.free(unsafe.Pointer(name))
	defer C.free(unsafe.Pointer(bid))
	return App{Name: C.GoString(name), BundleID: C.GoString(bid)}
}
