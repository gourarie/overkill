package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"net"
	"os"
	"sync"
	"time"
)

const (
	rfbVersionMsg = "RFB 003.008\n"

	secNone = 1

	// Client → Server
	msgSetPixelFormat           = 0
	msgSetEncodings             = 2
	msgFramebufferUpdateRequest = 3
	msgKeyEvent                 = 4
	msgPointerEvent             = 5
	msgSetDesktopSize           = 251

	// Server → Client
	msgFramebufferUpdate   = 0
	msgSetColourMapEntries = 1
	msgBell                = 2
	msgServerCutText       = 3

	encRaw                 uint32 = 0
	encCopyRect            uint32 = 1
	encCursor              uint32 = 0xFFFFFF11 // -239
	encDesktopSize         uint32 = 0xFFFFFF21 // -223
	encExtendedDesktopSize uint32 = 0xFFFFFECC // -308
	encDesktopName         uint32 = 0xFFFFFECD // -307
	encQEMUExtKeyEvent     uint32 = 0xFFFFFEFE // -258
	encQEMUPointerType     uint32 = 0xFFFFFEFF // -257
	encLEDState            uint32 = 0xFFFFFEFB // -261
)

// RFBClient implements a minimal VNC/RFB client for connecting to QEMU's VNC server.
type RFBClient struct {
	conn   net.Conn
	Width  uint16
	Height uint16
	fb     []byte // BGRA pixel data
	mu     sync.Mutex

	OnUpdate func(x, y, w, h int)
	OnResize func(w, h int)
}

func ConnectRFB(socketPath string, timeout time.Duration) (*RFBClient, error) {
	deadline := time.Now().Add(timeout)
	var conn net.Conn
	var err error

	for time.Now().Before(deadline) {
		conn, err = net.DialTimeout("unix", socketPath, 2*time.Second)
		if err == nil {
			break
		}
		time.Sleep(200 * time.Millisecond)
	}
	if err != nil {
		return nil, fmt.Errorf("connect to VNC socket: %w", err)
	}

	c := &RFBClient{conn: conn}
	if err := c.handshake(); err != nil {
		conn.Close()
		return nil, err
	}
	return c, nil
}

func (c *RFBClient) handshake() error {
	// Server version
	ver := make([]byte, 12)
	if _, err := io.ReadFull(c.conn, ver); err != nil {
		return fmt.Errorf("read version: %w", err)
	}

	// Client version
	if _, err := c.conn.Write([]byte(rfbVersionMsg)); err != nil {
		return fmt.Errorf("write version: %w", err)
	}

	// Security types
	var numTypes uint8
	if err := binary.Read(c.conn, binary.BigEndian, &numTypes); err != nil {
		return err
	}
	if numTypes == 0 {
		var errLen uint32
		binary.Read(c.conn, binary.BigEndian, &errLen)
		errMsg := make([]byte, errLen)
		io.ReadFull(c.conn, errMsg)
		return fmt.Errorf("security error: %s", string(errMsg))
	}
	types := make([]byte, numTypes)
	io.ReadFull(c.conn, types)

	// Select None
	c.conn.Write([]byte{secNone})

	// Security result
	var result uint32
	binary.Read(c.conn, binary.BigEndian, &result)
	if result != 0 {
		return fmt.Errorf("auth failed")
	}

	// ClientInit (shared)
	c.conn.Write([]byte{1})

	// ServerInit
	binary.Read(c.conn, binary.BigEndian, &c.Width)
	binary.Read(c.conn, binary.BigEndian, &c.Height)

	// Pixel format (16 bytes)
	io.ReadFull(c.conn, make([]byte, 16))

	// Server name
	var nameLen uint32
	binary.Read(c.conn, binary.BigEndian, &nameLen)
	io.ReadFull(c.conn, make([]byte, nameLen))

	// Set pixel format to BGRX (Cairo ARGB32 on little-endian = BGRA in memory)
	c.setPixelFormat()
	c.setEncodings()

	// Allocate framebuffer
	c.fb = make([]byte, int(c.Width)*int(c.Height)*4)

	return nil
}

func (c *RFBClient) setPixelFormat() {
	msg := make([]byte, 20)
	msg[0] = msgSetPixelFormat
	msg[4] = 32 // bpp
	msg[5] = 24 // depth
	msg[6] = 0  // little-endian
	msg[7] = 1  // true colour
	binary.BigEndian.PutUint16(msg[8:10], 255)  // red max
	binary.BigEndian.PutUint16(msg[10:12], 255) // green max
	binary.BigEndian.PutUint16(msg[12:14], 255) // blue max
	msg[14] = 16 // red shift  (byte order in memory: B G R X)
	msg[15] = 8  // green shift
	msg[16] = 0  // blue shift
	c.conn.Write(msg)
}

func (c *RFBClient) setEncodings() {
	msg := make([]byte, 4+4*4)
	msg[0] = msgSetEncodings
	binary.BigEndian.PutUint16(msg[2:4], 4)
	binary.BigEndian.PutUint32(msg[4:8], encCopyRect)
	binary.BigEndian.PutUint32(msg[8:12], encRaw)
	binary.BigEndian.PutUint32(msg[12:16], encDesktopSize)
	binary.BigEndian.PutUint32(msg[16:20], encExtendedDesktopSize)
	c.conn.Write(msg)
}

func (c *RFBClient) SetDesktopSize(w, h uint16) {
	// RFB SetDesktopSize message (type 251)
	// 1 screen, id=0, position 0,0
	msg := make([]byte, 24)
	msg[0] = msgSetDesktopSize
	// msg[1] = padding
	binary.BigEndian.PutUint16(msg[2:4], w)
	binary.BigEndian.PutUint16(msg[4:6], h)
	msg[6] = 1 // number of screens
	// msg[7] = padding
	// Screen 0: id=0, x=0, y=0, w, h, flags=0
	binary.BigEndian.PutUint32(msg[8:12], 0)  // id
	binary.BigEndian.PutUint16(msg[12:14], 0) // x
	binary.BigEndian.PutUint16(msg[14:16], 0) // y
	binary.BigEndian.PutUint16(msg[16:18], w)
	binary.BigEndian.PutUint16(msg[18:20], h)
	binary.BigEndian.PutUint32(msg[20:24], 0) // flags
	c.conn.Write(msg)
}

func (c *RFBClient) RequestFullUpdate() {
	msg := make([]byte, 10)
	msg[0] = msgFramebufferUpdateRequest
	msg[1] = 0 // non-incremental
	binary.BigEndian.PutUint16(msg[6:8], c.Width)
	binary.BigEndian.PutUint16(msg[8:10], c.Height)
	c.conn.Write(msg)
}

func (c *RFBClient) RequestIncrementalUpdate() {
	msg := make([]byte, 10)
	msg[0] = msgFramebufferUpdateRequest
	msg[1] = 1
	binary.BigEndian.PutUint16(msg[6:8], c.Width)
	binary.BigEndian.PutUint16(msg[8:10], c.Height)
	c.conn.Write(msg)
}

func (c *RFBClient) SendKey(down bool, key uint32) {
	msg := make([]byte, 8)
	msg[0] = msgKeyEvent
	if down {
		msg[1] = 1
	}
	binary.BigEndian.PutUint32(msg[4:8], key)
	c.conn.Write(msg)
}

func (c *RFBClient) SendPointer(buttons uint8, x, y uint16) {
	msg := make([]byte, 6)
	msg[0] = msgPointerEvent
	msg[1] = buttons
	binary.BigEndian.PutUint16(msg[2:4], x)
	binary.BigEndian.PutUint16(msg[4:6], y)
	c.conn.Write(msg)
}

// Framebuffer returns a locked reference to the pixel data. Caller must call UnlockFB when done.
func (c *RFBClient) LockFB() []byte {
	c.mu.Lock()
	return c.fb
}

func (c *RFBClient) UnlockFB() {
	c.mu.Unlock()
}

func (c *RFBClient) ReadLoop() error {
	for {
		var msgType uint8
		if err := binary.Read(c.conn, binary.BigEndian, &msgType); err != nil {
			return err
		}

		switch msgType {
		case msgFramebufferUpdate:
			hasPixels, err := c.handleFBUpdate()
			if err != nil {
				return err
			}
			if hasPixels {
				c.RequestIncrementalUpdate()
			} else {
				// Only got pseudo-encodings (e.g. ExtendedDesktopSize).
				// Throttle to avoid a tight loop that starves pixel data.
				time.Sleep(50 * time.Millisecond)
				c.RequestIncrementalUpdate()
			}

		case msgSetColourMapEntries:
			skip := make([]byte, 5)
			io.ReadFull(c.conn, skip)
			n := binary.BigEndian.Uint16(skip[3:5])
			io.ReadFull(c.conn, make([]byte, int(n)*6))

		case msgBell:
			// ignore

		case msgServerCutText:
			io.ReadFull(c.conn, make([]byte, 3))
			var length uint32
			binary.Read(c.conn, binary.BigEndian, &length)
			io.ReadFull(c.conn, make([]byte, length))

		default:
			return fmt.Errorf("unknown VNC message: %d", msgType)
		}
	}
}

func (c *RFBClient) handleFBUpdate() (hasPixels bool, err error) {
	var pad uint8
	var numRects uint16
	binary.Read(c.conn, binary.BigEndian, &pad)
	binary.Read(c.conn, binary.BigEndian, &numRects)

	for i := 0; i < int(numRects); i++ {
		var x, y, w, h uint16
		var encoding uint32
		binary.Read(c.conn, binary.BigEndian, &x)
		binary.Read(c.conn, binary.BigEndian, &y)
		binary.Read(c.conn, binary.BigEndian, &w)
		binary.Read(c.conn, binary.BigEndian, &h)
		binary.Read(c.conn, binary.BigEndian, &encoding)

		if isDebug() {
			fmt.Fprintf(os.Stderr, "[DEBUG] rect %d/%d: x=%d y=%d w=%d h=%d enc=%d (0x%08X)\n",
				i+1, numRects, x, y, w, h, encoding, encoding)
		}

		switch encoding {
		case encRaw:
			hasPixels = true
			pixels := make([]byte, int(w)*int(h)*4)
			if _, err := io.ReadFull(c.conn, pixels); err != nil {
				return false, err
			}
			c.mu.Lock()
			stride := int(c.Width) * 4
			for row := 0; row < int(h); row++ {
				dst := (int(y)+row)*stride + int(x)*4
				src := row * int(w) * 4
				end := dst + int(w)*4
				if end <= len(c.fb) && src+int(w)*4 <= len(pixels) {
					copy(c.fb[dst:end], pixels[src:src+int(w)*4])
				}
			}
			c.mu.Unlock()
			if c.OnUpdate != nil {
				c.OnUpdate(int(x), int(y), int(w), int(h))
			}

		case encCopyRect:
			hasPixels = true
			var srcX, srcY uint16
			binary.Read(c.conn, binary.BigEndian, &srcX)
			binary.Read(c.conn, binary.BigEndian, &srcY)
			c.mu.Lock()
			stride := int(c.Width) * 4
			tmp := make([]byte, int(w)*int(h)*4)
			for row := 0; row < int(h); row++ {
				src := (int(srcY)+row)*stride + int(srcX)*4
				dst := row * int(w) * 4
				if src+int(w)*4 <= len(c.fb) {
					copy(tmp[dst:dst+int(w)*4], c.fb[src:src+int(w)*4])
				}
			}
			for row := 0; row < int(h); row++ {
				dst := (int(y)+row)*stride + int(x)*4
				src := row * int(w) * 4
				if dst+int(w)*4 <= len(c.fb) {
					copy(c.fb[dst:dst+int(w)*4], tmp[src:src+int(w)*4])
				}
			}
			c.mu.Unlock()
			if c.OnUpdate != nil {
				c.OnUpdate(int(x), int(y), int(w), int(h))
			}

		case encDesktopSize:
			c.mu.Lock()
			changed := w != c.Width || h != c.Height
			c.Width = w
			c.Height = h
			c.fb = make([]byte, int(w)*int(h)*4)
			c.mu.Unlock()
			if changed && c.OnResize != nil {
				c.OnResize(int(w), int(h))
			}

		case encExtendedDesktopSize:
			// Read screen info: 1 byte num_screens, 3 bytes padding, then per-screen data
			var numScreens uint8
			binary.Read(c.conn, binary.BigEndian, &numScreens)
			io.ReadFull(c.conn, make([]byte, 3)) // padding
			// Each screen: 16 bytes (id:4, x:2, y:2, w:2, h:2, flags:4)
			io.ReadFull(c.conn, make([]byte, int(numScreens)*16))

			c.mu.Lock()
			changed := w != c.Width || h != c.Height
			c.Width = w
			c.Height = h
			if changed {
				c.fb = make([]byte, int(w)*int(h)*4)
			}
			c.mu.Unlock()
			if changed && c.OnResize != nil {
				c.OnResize(int(w), int(h))
			}

		case encCursor:
			// Cursor pseudo-encoding: pixel data + bitmask
			pixelBytes := int(w) * int(h) * 4
			maskBytes := ((int(w) + 7) / 8) * int(h)
			io.ReadFull(c.conn, make([]byte, pixelBytes+maskBytes))

		case encDesktopName:
			// DesktopName pseudo-encoding: u32 length + name
			var nameLen uint32
			binary.Read(c.conn, binary.BigEndian, &nameLen)
			if nameLen > 0 && nameLen < 1024 {
				io.ReadFull(c.conn, make([]byte, nameLen))
			}

		case encQEMUExtKeyEvent, encQEMUPointerType:
			// Capability declarations, no additional data

		case encLEDState:
			// 1 byte of LED state data
			io.ReadFull(c.conn, make([]byte, 1))

		default:
			if isDebug() {
				fmt.Fprintf(os.Stderr, "[DEBUG] unknown VNC encoding: %d (0x%08X), stream may desync\n", encoding, encoding)
			}
			return false, fmt.Errorf("unsupported encoding: %d", encoding)
		}
	}
	return hasPixels, nil
}

func (c *RFBClient) Close() {
	c.conn.Close()
}
