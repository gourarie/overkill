package main

/*
#cgo pkg-config: gtk+-3.0 cairo
#include <gtk/gtk.h>
#include <cairo/cairo.h>
#include <string.h>

static void copy_to_surface(cairo_surface_t *surf, const void *data, int w, int h) {
    cairo_surface_flush(surf);
    unsigned char *dst = cairo_image_surface_get_data(surf);
    int stride = cairo_image_surface_get_stride(surf);
    int src_stride = w * 4;
    const unsigned char *src = (const unsigned char *)data;
    for (int row = 0; row < h; row++) {
        memcpy(dst + row * stride, src + row * src_stride, src_stride);
    }
    cairo_surface_mark_dirty(surf);
}
*/
import "C"

import (
	"fmt"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"github.com/gotk3/gotk3/cairo"
	"github.com/gotk3/gotk3/gdk"
	"github.com/gotk3/gotk3/glib"
	"github.com/gotk3/gotk3/gtk"
)

type Viewer struct {
	rfb          *RFBClient
	win          *gtk.Window
	da           *gtk.DrawingArea
	surface      *cairo.Surface
	lastW        int
	lastH        int
	showContent  bool // true = render VNC framebuffer, false = dark splash
	wasGraphical bool // have we ever been in graphical mode (for shutdown detection)
}

func RunViewer(vncSocket string, hideBoot bool) error {
	gtk.Init(nil)

	rfb, err := ConnectRFB(vncSocket, 15*time.Second)
	if err != nil {
		return fmt.Errorf("vnc connect: %w", err)
	}

	v := &Viewer{
		rfb:         rfb,
		lastW:       int(rfb.Width),
		lastH:       int(rfb.Height),
		showContent: !hideBoot, // snapshot: show immediately; cold boot: wait for X
	}

	win, _ := gtk.WindowNew(gtk.WINDOW_TOPLEVEL)
	win.SetTitle("overkill")
	win.SetDefaultSize(int(rfb.Width), int(rfb.Height))
	win.SetRole("browser")
	v.win = win

	// Load custom icon
	iconPath := findAsset("overkill.svg")
	if iconPath != "" {
		if pb, err := gdk.PixbufNewFromFileAtSize(iconPath, 128, 128); err == nil {
			win.SetIcon(pb)
		}
	}

	da, _ := gtk.DrawingAreaNew()
	da.SetCanFocus(true)
	da.AddEvents(int(gdk.POINTER_MOTION_MASK |
		gdk.BUTTON_PRESS_MASK |
		gdk.BUTTON_RELEASE_MASK |
		gdk.KEY_PRESS_MASK |
		gdk.KEY_RELEASE_MASK |
		gdk.SCROLL_MASK |
		gdk.STRUCTURE_MASK))
	v.da = da
	win.Add(da)

	v.surface = cairo.CreateImageSurface(cairo.FORMAT_RGB24, int(rfb.Width), int(rfb.Height))

	// Draw handler — scale framebuffer to fit window
	da.Connect("draw", func(da *gtk.DrawingArea, cr *cairo.Context) {
		if !v.showContent {
			// Hide text console during boot and shutdown — show dark screen
			cr.SetSourceRGB(0.07, 0.07, 0.10)
			cr.Paint()
			return
		}

		rfb.mu.Lock()
		fbW, fbH := int(rfb.Width), int(rfb.Height)
		if len(rfb.fb) >= fbW*fbH*4 {
			C.copy_to_surface(
				(*C.cairo_surface_t)(unsafe.Pointer(v.surface.Native())),
				unsafe.Pointer(&rfb.fb[0]),
				C.int(fbW), C.int(fbH),
			)
		}
		rfb.mu.Unlock()

		cr.SetSourceSurface(v.surface, 0, 0)
		cr.Paint()
	})

	// Window resize → tell QEMU to resize the VM display
	var resizeTimer *time.Timer
	win.Connect("configure-event", func(win *gtk.Window, ev *gdk.Event) bool {
		w, h := win.GetSize()
		if w != v.lastW || h != v.lastH {
			v.lastW = w
			v.lastH = h
			// Debounce resize requests
			if resizeTimer != nil {
				resizeTimer.Stop()
			}
			resizeTimer = time.AfterFunc(150*time.Millisecond, func() {
				rfb.SetDesktopSize(uint16(w), uint16(h))
			})
		}
		return false
	})

	// Keyboard
	da.Connect("key-press-event", func(da *gtk.DrawingArea, ev *gdk.Event) bool {
		ke := gdk.EventKeyNewFromEvent(ev)
		rfb.SendKey(true, uint32(ke.KeyVal()))
		return true
	})
	da.Connect("key-release-event", func(da *gtk.DrawingArea, ev *gdk.Event) bool {
		ke := gdk.EventKeyNewFromEvent(ev)
		rfb.SendKey(false, uint32(ke.KeyVal()))
		return true
	})

	// Mouse
	var buttonMask uint8
	da.Connect("motion-notify-event", func(da *gtk.DrawingArea, ev *gdk.Event) bool {
		me := gdk.EventMotionNewFromEvent(ev)
		x, y := me.MotionVal()
		rfb.SendPointer(buttonMask, uint16(x), uint16(y))
		return true
	})
	da.Connect("button-press-event", func(da *gtk.DrawingArea, ev *gdk.Event) bool {
		be := gdk.EventButtonNewFromEvent(ev)
		x, y := be.MotionVal()
		btn := be.Button()
		buttonMask |= 1 << (btn - 1)
		rfb.SendPointer(buttonMask, uint16(x), uint16(y))
		da.GrabFocus()
		return true
	})
	da.Connect("button-release-event", func(da *gtk.DrawingArea, ev *gdk.Event) bool {
		be := gdk.EventButtonNewFromEvent(ev)
		x, y := be.MotionVal()
		btn := be.Button()
		buttonMask &^= 1 << (btn - 1)
		rfb.SendPointer(buttonMask, uint16(x), uint16(y))
		return true
	})
	da.Connect("scroll-event", func(da *gtk.DrawingArea, ev *gdk.Event) bool {
		raw := (*C.GdkEventScroll)(unsafe.Pointer(ev.Native()))
		x := uint16(raw.x)
		y := uint16(raw.y)
		var scrollBtn uint8
		switch gdk.ScrollDirection(raw.direction) {
		case gdk.SCROLL_UP:
			scrollBtn = 1 << 3
		case gdk.SCROLL_DOWN:
			scrollBtn = 1 << 4
		case gdk.SCROLL_LEFT:
			scrollBtn = 1 << 5
		case gdk.SCROLL_RIGHT:
			scrollBtn = 1 << 6
		default:
			return false
		}
		rfb.SendPointer(buttonMask|scrollBtn, x, y)
		rfb.SendPointer(buttonMask, x, y)
		return true
	})

	// VNC callbacks
	rfb.OnUpdate = func(x, y, w, h int) {
		glib.IdleAdd(func() {
			v.da.QueueDrawArea(x, y, w, h)
		})
	}

	rfb.OnResize = func(w, h int) {
		glib.IdleAdd(func() {
			v.surface = cairo.CreateImageSurface(cairo.FORMAT_RGB24, w, h)

			isGraphical := w >= 1024 && h >= 768
			if isGraphical {
				if !v.showContent {
					v.win.Resize(w, h)
				}
				v.showContent = true
				v.wasGraphical = true
				// Resize window to match VNC framebuffer so content is 1:1
				curW, curH := v.win.GetSize()
				if curW != w || curH != h {
					v.win.Resize(w, h)
				}
			} else if v.wasGraphical {
				v.showContent = false
			}

			v.lastW = w
			v.lastH = h
			v.da.QueueDraw()
			rfb.RequestFullUpdate()
		})
	}

	win.Connect("destroy", func() {
		rfb.Close()
		gtk.MainQuit()
	})

	win.ShowAll()
	da.GrabFocus()

	rfb.RequestFullUpdate()

	go func() {
		if err := rfb.ReadLoop(); err != nil {
			if isDebug() {
				fmt.Fprintf(os.Stderr, "[DEBUG] VNC read loop ended: %v\n", err)
			}
		}
		glib.IdleAdd(func() {
			v.win.Close()
		})
	}()

	gtk.Main()
	return nil
}

func findAsset(name string) string {
	// Check next to the executable
	if exe, err := os.Executable(); err == nil {
		p := filepath.Join(filepath.Dir(exe), "assets", name)
		if _, err := os.Stat(p); err == nil {
			return p
		}
	}
	// Check relative to working directory
	p := filepath.Join("assets", name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	// Check in source tree
	p = filepath.Join(filepath.Dir(os.Args[0]), "assets", name)
	if _, err := os.Stat(p); err == nil {
		return p
	}
	return ""
}
