// Package xtest holds test-only X11 clients (an ICCCM selection owner and requestor written directly against the
// X protocol) so tests can exercise behaviour of real, non-xclip applications, such as INCR transfers.
// It is internal and used only from tests.
package xtest

import (
	"bytes"
	"image"
	"image/png"
	"math/rand"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jezek/xgb"
	"github.com/jezek/xgb/xproto"
)

// Large X11 selections travel by the INCR protocol (ICCCM 2.7.2): instead of one property holding the data,
// the owner answers with a property of type INCR and then delivers it in chunks, one per time the requestor
// deletes the property. xclip implements INCR on both sides, but the daemon had never been shown to work with
// it, and a real application (GTK, Qt, a browser) is a DIFFERENT owner/requestor than xclip. These tests
// provide a hand-written ICCCM owner and requestor, so INCR is forced and OBSERVED rather than assumed.

type xconn struct {
	c      *xgb.Conn
	win    xproto.Window
	clip   xproto.Atom
	targ   xproto.Atom
	incr   xproto.Atom
	prop   xproto.Atom
	pngTgt xproto.Atom
	atomTy xproto.Atom
}

func newXConn(t *testing.T, display string) *xconn {
	t.Helper()
	c, err := xgb.NewConnDisplay(display)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(c.Close)

	screen := xproto.Setup(c).DefaultScreen(c)
	wid, err := xproto.NewWindowId(c)
	if err != nil {
		t.Fatal(err)
	}
	if err := xproto.CreateWindowChecked(c, 0, wid, screen.Root, 0, 0, 1, 1, 0, xproto.WindowClassInputOnly,
		screen.RootVisual, xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange}).Check(); err != nil {
		t.Fatal(err)
	}

	intern := func(name string) xproto.Atom {
		r, err := xproto.InternAtom(c, false, uint16(len(name)), name).Reply()
		if err != nil {
			t.Fatal(err)
		}
		return r.Atom
	}

	return &xconn{
		c: c, win: wid,
		clip: intern("CLIPBOARD"), targ: intern("TARGETS"), incr: intern("INCR"),
		prop: intern("CLIPSHARE_TEST_PROP"), pngTgt: intern("image/png"), atomTy: intern("ATOM"),
	}
}

// incrOwner owns CLIPBOARD and serves image/png. With forceIncr it always answers by INCR, in chunk-sized
// pieces, like a real application serving a large image. stallAfter > 0 makes it stop answering after that
// many chunks (a crashed or hung owner).
type IncrOwner struct {
	*xconn
	data       []byte
	chunk      int
	forceIncr  bool
	stallAfter int

	usedIncr atomic.Bool
	served   atomic.Int32
	stop     chan struct{}
	wg       sync.WaitGroup
}

// StartIncrOwner makes a window own CLIPBOARD and serve image/png (see IncrOwner).
func StartIncrOwner(t *testing.T, display string, data []byte, forceIncr bool, stallAfter int) *IncrOwner {
	t.Helper()
	o := &IncrOwner{xconn: newXConn(t, display), data: data, chunk: 64 * 1024, forceIncr: forceIncr, stallAfter: stallAfter, stop: make(chan struct{})}

	if err := xproto.SetSelectionOwnerChecked(o.c, o.win, o.clip, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}

	o.wg.Add(1)
	go o.loop()
	t.Cleanup(func() { close(o.stop); o.c.Close(); o.wg.Wait() })
	return o
}

func (o *IncrOwner) notify(req xproto.SelectionRequestEvent, prop xproto.Atom) {
	ev := xproto.SelectionNotifyEvent{Time: req.Time, Requestor: req.Requestor, Selection: req.Selection, Target: req.Target, Property: prop}
	_ = xproto.SendEventChecked(o.c, false, req.Requestor, 0, string(ev.Bytes())).Check()
}

func (o *IncrOwner) loop() {
	defer o.wg.Done()

	type transfer struct {
		req  xproto.SelectionRequestEvent
		sent int
	}
	var active *transfer

	for {
		ev, err := o.c.WaitForEvent()
		if ev == nil && err == nil {
			return // connection closed
		}
		if err != nil {
			continue
		}

		switch e := ev.(type) {
		case xproto.SelectionRequestEvent:
			prop := e.Property
			if prop == 0 {
				prop = e.Target
			}
			switch e.Target {
			case o.targ:
				b := make([]byte, 8)
				xgb.Put32(b, uint32(o.targ))
				xgb.Put32(b[4:], uint32(o.pngTgt))
				_ = xproto.ChangeProperty(o.c, xproto.PropModeReplace, e.Requestor, prop, o.atomTy, 32, 2, b)
				o.notify(e, prop)

			case o.pngTgt:
				o.served.Add(1)
				if !o.forceIncr && len(o.data) <= o.chunk {
					_ = xproto.ChangeProperty(o.c, xproto.PropModeReplace, e.Requestor, prop, o.pngTgt, 8, uint32(len(o.data)), o.data)
					o.notify(e, prop)
					continue
				}
				// Announce INCR with the total size, then wait for the requestor to delete the property.
				o.usedIncr.Store(true)
				// We need PropertyNotify on the requestor's window to see the deletions.
				_ = xproto.ChangeWindowAttributes(o.c, e.Requestor, xproto.CwEventMask, []uint32{xproto.EventMaskPropertyChange})
				b := make([]byte, 4)
				xgb.Put32(b, uint32(len(o.data)))
				_ = xproto.ChangeProperty(o.c, xproto.PropModeReplace, e.Requestor, prop, o.incr, 32, 1, b)
				o.notify(e, prop)
				active = &transfer{req: e}

			default:
				o.notify(e, 0) // refuse
			}

		case xproto.PropertyNotifyEvent:
			if active == nil || e.State != xproto.PropertyDelete || e.Window != active.req.Requestor || e.Atom != active.req.Property && !(active.req.Property == 0 && e.Atom == active.req.Target) {
				continue
			}
			prop := active.req.Property
			if prop == 0 {
				prop = active.req.Target
			}
			if o.stallAfter > 0 && active.sent >= o.stallAfter*o.chunk {
				continue // go silent: never deliver another chunk, never the terminator
			}
			end := active.sent + o.chunk
			if end > len(o.data) {
				end = len(o.data)
			}
			piece := o.data[active.sent:end]
			_ = xproto.ChangeProperty(o.c, xproto.PropModeReplace, active.req.Requestor, prop, o.pngTgt, 8, uint32(len(piece)), piece)
			if len(piece) == 0 {
				active = nil // the zero-length terminator has been written
			} else {
				active.sent = end
			}
		}
	}
}

// RequestPNG plays an application pasting target image/png from whoever owns CLIPBOARD, handling INCR.
// It reports whether the owner used INCR.
// RequestPNG pastes image/png from whoever owns CLIPBOARD, handling INCR.
func RequestPNG(t *testing.T, display string) (data []byte, usedIncr bool) {
	t.Helper()
	x := newXConn(t, display)

	if err := xproto.ConvertSelectionChecked(x.c, x.win, x.clip, x.pngTgt, x.prop, xproto.TimeCurrentTime).Check(); err != nil {
		t.Fatal(err)
	}

	deadline := time.After(30 * time.Second)
	events := make(chan xgb.Event, 256)
	go func() {
		for {
			ev, err := x.c.WaitForEvent()
			if ev == nil && err == nil {
				close(events)
				return
			}
			if ev != nil {
				events <- ev
			}
		}
	}()

	incrMode := false
	for {
		select {
		case <-deadline:
			t.Fatal("timed out pasting the image")
		case ev, ok := <-events:
			if !ok {
				t.Fatal("connection lost")
			}
			switch e := ev.(type) {
			case xproto.SelectionNotifyEvent:
				if e.Property == 0 {
					t.Fatal("the owner refused image/png")
				}
				r, err := xproto.GetProperty(x.c, true, x.win, x.prop, xproto.GetPropertyTypeAny, 0, 1<<24).Reply()
				if err != nil {
					t.Fatal(err)
				}
				if r.Type == x.incr {
					incrMode, usedIncr = true, true
					continue
				}
				return r.Value, false
			case xproto.PropertyNotifyEvent:
				if !incrMode || e.State != xproto.PropertyNewValue || e.Window != x.win || e.Atom != x.prop {
					continue
				}
				r, err := xproto.GetProperty(x.c, true, x.win, x.prop, xproto.GetPropertyTypeAny, 0, 1<<24).Reply()
				if err != nil {
					t.Fatal(err)
				}
				if len(r.Value) == 0 {
					return data, true
				}
				data = append(data, r.Value...)
			}
		}
	}
}

// Served reports how many image/png requests the owner has received.
func (o *IncrOwner) Served() int { return int(o.served.Load()) }

// UsedIncr reports whether the owner answered a request by INCR.
func (o *IncrOwner) UsedIncr() bool { return o.usedIncr.Load() }

// NoisePNG returns a valid PNG of roughly targetBytes made of incompressible noise.
func NoisePNG(tb testing.TB, targetBytes int) []byte {
	tb.Helper()
	side := 1
	for side*side < targetBytes {
		side++
	}
	img := image.NewGray(image.Rect(0, 0, side, side))
	rand.New(rand.NewSource(1)).Read(img.Pix)
	var buf bytes.Buffer
	if err := (&png.Encoder{CompressionLevel: png.NoCompression}).Encode(&buf, img); err != nil {
		tb.Fatal(err)
	}
	return buf.Bytes()
}
