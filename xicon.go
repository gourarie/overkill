package main

/*
#cgo LDFLAGS: -lX11
#include <X11/Xlib.h>
#include <X11/Xatom.h>
#include <stdlib.h>

static int set_window_icon(unsigned long window_id, unsigned long *data, int nelements) {
    Display *dpy = XOpenDisplay(NULL);
    if (!dpy) return -1;

    Atom net_wm_icon = XInternAtom(dpy, "_NET_WM_ICON", False);
    Atom cardinal = XInternAtom(dpy, "CARDINAL", False);

    XChangeProperty(dpy, (Window)window_id, net_wm_icon, cardinal, 32,
                    PropModeReplace, (unsigned char *)data, nelements);
    XFlush(dpy);
    XCloseDisplay(dpy);
    return 0;
}
*/
import "C"

import (
	"bytes"
	"image"
	"image/png"
	"unsafe"
)

// setWindowIcon sets _NET_WM_ICON on the given X11 window using the embedded PNG icon.
func setWindowIcon(windowID uint64, pngData []byte) error {
	img, err := png.Decode(bytes.NewReader(pngData))
	if err != nil {
		return err
	}

	bounds := img.Bounds()
	w, h := bounds.Dx(), bounds.Dy()

	// _NET_WM_ICON format: width, height, then w*h ARGB pixels (each as uint32 in a C ulong)
	data := make([]C.ulong, 2+w*h)
	data[0] = C.ulong(w)
	data[1] = C.ulong(h)

	for y := bounds.Min.Y; y < bounds.Max.Y; y++ {
		for x := bounds.Min.X; x < bounds.Max.X; x++ {
			r, g, b, a := img.At(x, y).RGBA()
			// RGBA() returns 16-bit values, shift to 8-bit
			pixel := (uint32(a>>8) << 24) | (uint32(r>>8) << 16) | (uint32(g>>8) << 8) | uint32(b>>8)
			idx := 2 + (y-bounds.Min.Y)*w + (x - bounds.Min.X)
			data[idx] = C.ulong(pixel)
		}
	}

	ret := C.set_window_icon(C.ulong(windowID), (*C.ulong)(unsafe.Pointer(&data[0])), C.int(len(data)))
	if ret != 0 {
		return image.ErrFormat
	}
	return nil
}
