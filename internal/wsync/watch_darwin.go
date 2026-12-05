//go:build darwin && cgo

package wsync

/*
#cgo LDFLAGS: -framework CoreServices
#include <CoreServices/CoreServices.h>
#include <dispatch/dispatch.h>
#include <stdlib.h>

extern void wsyncEvents(uintptr_t info, size_t n, char **paths, FSEventStreamEventFlags *flags);

static void wsyncCallback(ConstFSEventStreamRef ref, void *info, size_t n, void *paths,
		const FSEventStreamEventFlags flags[], const FSEventStreamEventId ids[]) {
	wsyncEvents((uintptr_t)info, n, (char **)paths, (FSEventStreamEventFlags *)flags);
}

static FSEventStreamRef wsyncStart(char **paths, int n, uintptr_t info, double latency) {
	CFStringRef *strs = malloc(sizeof(CFStringRef) * n);
	for (int i = 0; i < n; i++) strs[i] = CFStringCreateWithCString(NULL, paths[i], kCFStringEncodingUTF8);
	CFArrayRef arr = CFArrayCreate(NULL, (const void **)strs, n, &kCFTypeArrayCallBacks);
	for (int i = 0; i < n; i++) CFRelease(strs[i]);
	free(strs);
	FSEventStreamContext ctx = {0, (void *)info, NULL, NULL, NULL};
	FSEventStreamRef s = FSEventStreamCreate(NULL, wsyncCallback, &ctx, arr, kFSEventStreamEventIdSinceNow, latency,
		kFSEventStreamCreateFlagFileEvents | kFSEventStreamCreateFlagNoDefer | kFSEventStreamCreateFlagWatchRoot);
	CFRelease(arr);
	if (!s) return NULL;
	FSEventStreamSetDispatchQueue(s, dispatch_queue_create("skybuild.wsync", NULL));
	if (!FSEventStreamStart(s)) {
		FSEventStreamInvalidate(s);
		FSEventStreamRelease(s);
		return NULL;
	}
	return s;
}

static void wsyncStop(FSEventStreamRef s) {
	FSEventStreamStop(s);
	FSEventStreamInvalidate(s);
	FSEventStreamRelease(s);
}
*/
import "C"

import (
	"context"
	"errors"
	"sync"
	"unsafe"
)

// FSEvents: the Mac tells us which files changed under the folders, however many there are.
// What it says is kept in a queue (watchq.go) until the sync reads it: it may be busy for many
// minutes (a first copy).

var (
	fsWatchMu   sync.Mutex
	fsWatches   = map[uintptr]*watchQueue{}
	fsWatchNext uintptr
)

// deliver takes a batch of FSEvents news (rescan: some was lost, or a folder must be looked
// at whole).
func deliver(info uintptr, paths []string, rescan bool) {
	fsWatchMu.Lock()
	q := fsWatches[info]
	fsWatchMu.Unlock()
	if q != nil {
		q.add(paths, rescan)
	}
}

func (Local) Watch(ctx context.Context, roots []string) (<-chan []string, error) {
	if len(roots) == 0 {
		return nil, errors.New("nothing to watch")
	}
	cs := make([]*C.char, len(roots))
	for i, r := range roots {
		cs[i] = C.CString(r)
	}
	defer func() {
		for _, c := range cs {
			C.free(unsafe.Pointer(c))
		}
	}()
	q := newWatchQueue(ctx, 0) // FSEvents gathers news itself (latency)
	fsWatchMu.Lock()
	fsWatchNext++
	id := fsWatchNext
	fsWatches[id] = q
	fsWatchMu.Unlock()
	s := C.wsyncStart((**C.char)(unsafe.Pointer(&cs[0])), C.int(len(cs)), C.uintptr_t(id), 0.15)
	if s == nil {
		fsWatchMu.Lock()
		delete(fsWatches, id)
		fsWatchMu.Unlock()
		q.close()
		return nil, errors.New("FSEvents didn't start")
	}
	go func() {
		<-ctx.Done()
		C.wsyncStop(s)
		fsWatchMu.Lock()
		delete(fsWatches, id)
		fsWatchMu.Unlock()
		q.close()
	}()
	return q.out, nil
}
