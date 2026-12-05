//go:build darwin && cgo

// Package clip reads images from this Mac's clipboard, so they can be pasted on a machine
// (engine.ShareClipboard).
package clip

/*
#cgo CFLAGS: -x objective-c -fobjc-arc
#cgo LDFLAGS: -framework AppKit
#import <AppKit/AppKit.h>
#include <stdlib.h>

static NSPasteboard *board(const char *name) {
	if (name == NULL || name[0] == 0) return [NSPasteboard generalPasteboard];
	return [NSPasteboard pasteboardWithName:[NSString stringWithUTF8String:name]];
}

static long clipChange(const char *name) {
	@autoreleasepool { return (long)[board(name) changeCount]; }
}

// The clipboard's image as PNG (malloc'd, the caller frees it), at most maxSide pixels on its
// longer side when it is bigger than big bytes; NULL when the clipboard holds no image.
static void *clipImage(const char *name, int maxSide, long big, size_t *n) {
	*n = 0;
	@autoreleasepool {
		NSPasteboard *pb = board(name);
		NSArray *types = [pb types];
		NSData *png = nil, *other = nil;
		if ([types containsObject:NSPasteboardTypePNG]) png = [pb dataForType:NSPasteboardTypePNG];
		if (png == nil && [types containsObject:NSPasteboardTypeTIFF]) other = [pb dataForType:NSPasteboardTypeTIFF];
		if (png == nil && other == nil && [types containsObject:@"public.jpeg"]) other = [pb dataForType:@"public.jpeg"];
		if (png == nil && other == nil) return NULL;
		NSData *out = png;
		if (png == nil || (long)png.length > big) {
			NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:(png ? png : other)];
			if (rep == nil) return NULL;
			NSInteger w = rep.pixelsWide, h = rep.pixelsHigh;
			if (w <= 0 || h <= 0) return NULL;
			if (maxSide > 0 && (w > maxSide || h > maxSide)) {
				double s = (double)maxSide / (double)(w > h ? w : h);
				NSInteger nw = (NSInteger)(w * s + 0.5), nh = (NSInteger)(h * s + 0.5);
				NSBitmapImageRep *dst = [[NSBitmapImageRep alloc] initWithBitmapDataPlanes:NULL pixelsWide:nw pixelsHigh:nh
					bitsPerSample:8 samplesPerPixel:4 hasAlpha:YES isPlanar:NO colorSpaceName:NSDeviceRGBColorSpace bytesPerRow:0 bitsPerPixel:0];
				if (dst == nil) return NULL;
				[NSGraphicsContext saveGraphicsState];
				NSGraphicsContext *ctx = [NSGraphicsContext graphicsContextWithBitmapImageRep:dst];
				[NSGraphicsContext setCurrentContext:ctx];
				ctx.imageInterpolation = NSImageInterpolationHigh;
				[rep drawInRect:NSMakeRect(0, 0, nw, nh) fromRect:NSZeroRect operation:NSCompositingOperationCopy fraction:1.0 respectFlipped:NO hints:nil];
				[ctx flushGraphics];
				[NSGraphicsContext restoreGraphicsState];
				rep = dst;
			}
			out = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
		}
		if (out == nil || out.length == 0) return NULL;
		void *buf = malloc(out.length);
		if (buf == NULL) return NULL;
		memcpy(buf, out.bytes, out.length);
		*n = out.length;
		return buf;
	}
}

// For tests: puts PNG bytes on a pasteboard of its own (never the clipboard), or clears it.
static void clipSet(const char *name, const void *data, size_t n) {
	@autoreleasepool {
		NSPasteboard *pb = board(name);
		[pb clearContents];
		if (n > 0) [pb setData:[NSData dataWithBytes:data length:n] forType:NSPasteboardTypePNG];
		else [pb setString:@"text" forType:NSPasteboardTypeString];
	}
}
// The clipboard's text (malloc'd), NULL when it holds none.
static char *clipText(const char *name) {
	@autoreleasepool {
		NSString *s = [board(name) stringForType:NSPasteboardTypeString];
		if (s == nil) return NULL;
		return strdup([s UTF8String]);
	}
}

// The files copied (in Finder), one path a line (malloc'd), NULL when none.
static char *clipFiles(const char *name) {
	@autoreleasepool {
		NSArray *urls = [board(name) readObjectsForClasses:@[[NSURL class]] options:@{NSPasteboardURLReadingFileURLsOnlyKey: @YES}];
		if (urls.count == 0) return NULL;
		NSMutableArray *paths = [NSMutableArray array];
		for (NSURL *u in urls) if (u.path) [paths addObject:u.path];
		if (paths.count == 0) return NULL;
		return strdup([[paths componentsJoinedByString:@"\n"] UTF8String]);
	}
}

static int clipPutText(const char *name, const char *s) {
	@autoreleasepool {
		NSPasteboard *pb = board(name);
		[pb clearContents];
		return [pb setString:[NSString stringWithUTF8String:s] forType:NSPasteboardTypeString] ? 1 : 0;
	}
}

// Puts a picture (any format the Mac reads) on the clipboard, as PNG and TIFF.
static int clipPutImage(const char *name, const void *data, size_t n) {
	@autoreleasepool {
		NSBitmapImageRep *rep = [NSBitmapImageRep imageRepWithData:[NSData dataWithBytes:data length:n]];
		if (rep == nil) return 0;
		NSData *png = [rep representationUsingType:NSBitmapImageFileTypePNG properties:@{}];
		NSData *tiff = [rep TIFFRepresentation];
		if (png == nil) return 0;
		NSPasteboard *pb = board(name);
		[pb clearContents];
		[pb declareTypes:@[NSPasteboardTypePNG, NSPasteboardTypeTIFF] owner:nil];
		[pb setData:png forType:NSPasteboardTypePNG];
		if (tiff) [pb setData:tiff forType:NSPasteboardTypeTIFF];
		return 1;
	}
}
*/
import "C"

import (
	"errors"
	"runtime"
	"strings"
	"unsafe"
)

// Supported says whether this computer's clipboard can be read here.
const Supported = true

func cname(board string) (*C.char, func()) {
	if board == "" {
		return nil, func() {}
	}
	c := C.CString(board)
	return c, func() { C.free(unsafe.Pointer(c)) }
}

// Change is a number that changes whenever something is copied (board "" is the clipboard).
func Change(board string) int64 {
	c, free := cname(board)
	defer free()
	return int64(C.clipChange(c))
}

// Image is the clipboard's image as PNG, nil when it holds none. One bigger than big bytes is
// scaled down to maxSide pixels on its longer side.
func Image(board string, maxSide int, big int64) []byte {
	runtime.LockOSThread() // drawing uses this thread's graphics context
	defer runtime.UnlockOSThread()
	c, free := cname(board)
	defer free()
	var n C.size_t
	p := C.clipImage(c, C.int(maxSide), C.long(big), &n)
	if p == nil {
		return nil
	}
	defer C.free(p)
	return C.GoBytes(p, C.int(n))
}

// SetForTest puts png on a named pasteboard (never the clipboard); nil puts text there instead.
func SetForTest(board string, png []byte) {
	if board == "" {
		panic("clip.SetForTest: only a named pasteboard")
	}
	c, free := cname(board)
	defer free()
	var p unsafe.Pointer
	if len(png) > 0 {
		p = C.CBytes(png)
		defer C.free(p)
	}
	C.clipSet(c, p, C.size_t(len(png)))
}

// Text is the clipboard's text; ok is false when it holds none.
func Text(board string) (string, bool) {
	c, free := cname(board)
	defer free()
	p := C.clipText(c)
	if p == nil {
		return "", false
	}
	defer C.free(unsafe.Pointer(p))
	return C.GoString(p), true
}

// Files are the paths of files copied (in Finder), if that's what the clipboard holds.
func Files(board string) []string {
	c, free := cname(board)
	defer free()
	p := C.clipFiles(c)
	if p == nil {
		return nil
	}
	defer C.free(unsafe.Pointer(p))
	return strings.Split(C.GoString(p), "\n")
}

// SetText puts text on the clipboard (board "" is the person's own).
func SetText(board, s string) error {
	c, free := cname(board)
	defer free()
	cs := C.CString(strings.ReplaceAll(s, "\x00", ""))
	defer C.free(unsafe.Pointer(cs))
	if C.clipPutText(c, cs) == 0 {
		return errors.New("the clipboard didn't take it")
	}
	return nil
}

// SetImage puts a picture (PNG, JPEG, GIF, TIFF…) on the clipboard.
func SetImage(board string, data []byte) error {
	if len(data) == 0 {
		return errors.New("no picture")
	}
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	c, free := cname(board)
	defer free()
	p := C.CBytes(data)
	defer C.free(p)
	if C.clipPutImage(c, p, C.size_t(len(data))) == 0 {
		return errors.New("that isn't a picture the Mac can read")
	}
	return nil
}
