//go:build darwin && cgo

package wsync

/*
#include <CoreServices/CoreServices.h>
*/
import "C"

import "unsafe"

//export wsyncEvents
func wsyncEvents(info C.uintptr_t, n C.size_t, paths **C.char, flags *C.FSEventStreamEventFlags) {
	ps := unsafe.Slice(paths, int(n))
	fl := unsafe.Slice(flags, int(n))
	out := make([]string, 0, int(n))
	rescan := false
	for i := range ps {
		f := fl[i]
		if f&(C.kFSEventStreamEventFlagMustScanSubDirs|C.kFSEventStreamEventFlagUserDropped|C.kFSEventStreamEventFlagKernelDropped|C.kFSEventStreamEventFlagRootChanged) != 0 {
			rescan = true
		}
		out = append(out, C.GoString(ps[i]))
	}
	deliver(uintptr(info), out, rescan)
}
