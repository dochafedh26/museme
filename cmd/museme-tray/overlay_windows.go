//go:build windows

// Professional screen-control overlay: glowing frame around the
// primary screen, top-center pill ("Muse is controlling your screen"
// + countdown + clickable red Stop), cursor halo, click ripples and
// a floating activity capsule that follows the cursor with a smooth
// lag (spinner, state + elapsed, task label; docs/CONTROL.md), in
// the style of browser-agent control banners. The capsule replaced
// the old bottom action-label toast. It is click-through and never
// takes focus; Stop stays on the pill, because a stop button on a
// cursor-following capsule would flee the user's own cursor.
//
// All overlay windows are layered, topmost, no-activate and
// click-through except the pill's Stop segment (WM_NCHITTEST). They
// are excluded from capture via SetWindowDisplayAffinity
// (WDA_EXCLUDEFROMCAPTURE, fallback WDA_MONITOR) so screenshots never
// contain the overlay; if affinity is unavailable the overlay is
// hidden around BitBlt instead. Overlay failure never breaks control:
// it balloons once and control continues without it. Primary monitor
// only. Window creation/rendering happens on the tray message-loop
// thread; other goroutines only post wmOverlay / set state.
package main

import (
	"fmt"
	"math"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"museme/internal/activity"
)

var (
	procUpdateLayeredWindow   = user32.NewProc("UpdateLayeredWindow")
	procSetWindowDisplayAffin = user32.NewProc("SetWindowDisplayAffinity")
	procSetTimer              = user32.NewProc("SetTimer")
	procKillTimer             = user32.NewProc("KillTimer")
	procPostMessageW          = user32.NewProc("PostMessageW")
	procShowWindow            = user32.NewProc("ShowWindow")
	procSetWindowPos          = user32.NewProc("SetWindowPos")
	procGetWindowRect         = user32.NewProc("GetWindowRect")
	procDestroyWindow         = user32.NewProc("DestroyWindow")
	procCreateDIBSection      = gdi32.NewProc("CreateDIBSection")
	procCreateFontW           = gdi32.NewProc("CreateFontW")
	procDrawTextW             = user32.NewProc("DrawTextW")
	procSetTextColor          = gdi32.NewProc("SetTextColor")
	procSetBkMode             = gdi32.NewProc("SetBkMode")
)

const (
	wmTimer         = 0x0113
	wmDisplayChange = 0x007E
	wmNCHitTest     = 0x0084
	wmLButtonDown   = 0x0201
	wmOverlay       = wmApp + 2
	overlayTimerID  = 42

	wsPopup         = 0x80000000
	wsExLayered     = 0x00080000
	wsExTransparent = 0x00000020
	wsExToolWindow  = 0x00000080
	wsExNoActivate  = 0x08000000
	wsExTopMost     = 0x00000008

	swHide           = 0
	swShowNoActivate = 4
	htTransparent    = -1
	htClient         = 1

	// SetWindowDisplayAffinity values (winuser.h).
	wdaMonitor            = 0x00000001
	wdaExcludeFromCapture = 0x00000011

	ulwAlpha   = 0x00000002
	acSrcOver  = 0x00
	acSrcAlpha = 0x01
)

type rect struct{ left, top, right, bottom int32 }
type size struct{ cx, cy int32 }
type blendFunc struct{ op, flags, alpha, format byte }

type overlayState struct {
	mu          sync.Mutex
	visible     bool
	fade        float64
	fadingOut   bool
	broken      bool
	affinityOK  bool
	rippleX     int
	rippleY     int
	rippleStart time.Time
	hoverStop   bool
	// Activity capsule (internal/activity state machine).
	tracker  activity.Tracker
	capX     float64 // eased capsule position
	capY     float64
	capInit  bool
	capFade  float64
	lastView activity.View
	hasView  bool
	lastTick time.Time
}

var ov = &overlayState{}

var ovWin struct {
	frameTop, frameBottom, frameLeft, frameRight uintptr
	pill, halo, ripple, capsule                  uintptr
	created                                      bool
}

const (
	pillW, pillH = 620, 66
	capsuleH     = activity.CapsuleHeight
	haloSize     = 88
	rippleSize   = 220
	frameStrip   = 28
)

func stopRect() rect { return rect{pillW - 118, 13, pillW - 14, pillH - 13} }

// overlayNotify asks the message-loop thread to sync overlay visibility
// with control state. Safe from any goroutine.
func overlayNotify() {
	if hwnd != 0 {
		procPostMessageW.Call(hwnd, wmOverlay, 0, 0)
	}
}

// --- activity capsule state (any goroutine; rendering on tick) -----------

// overlayActivityReset starts the capsule for a new control session.
func overlayActivityReset() {
	ov.tracker.Reset(time.Now())
	overlayNotify()
}

// overlayActivityStop clears the capsule (control session ended).
func overlayActivityStop() {
	ov.tracker.Stop()
}

// overlayActivitySet applies an explicit Muse update
// (kind "activity"); validated agent-side and again in the tray.
func overlayActivitySet(state activity.State, label string) {
	ov.tracker.SetExplicit(state, label, time.Now())
	overlayNotify()
}

// overlayActivityClear hides the capsule until the next update.
func overlayActivityClear() {
	ov.tracker.Clear()
	overlayNotify()
}

// overlayAutoActivity derives a transient capsule update from an
// input/session action (screenshot=Looking, type=Typing,
// click=label/Clicking, ...). It shows while the action runs;
// overlayActivityLinger then lets it revert to the explicit base.
func overlayAutoActivity(action, label string) {
	if state, text, ok := activity.Derive(action, label); ok {
		ov.tracker.SetTransient(state, text, time.Now(), 30*time.Second)
		overlayNotify()
	}
}

func overlayActivityLinger() {
	ov.tracker.LingerTransient(time.Now(), 900*time.Millisecond)
}

func overlayRipple(x, y int) {
	ov.mu.Lock()
	ov.rippleX, ov.rippleY = x, y
	ov.rippleStart = time.Now()
	ov.mu.Unlock()
	overlayNotify()
}

// overlayAffinityOK reports whether capture exclusion is in effect;
// screenshot hides the overlay around BitBlt when it is not.
func overlayAffinityOK() bool {
	ov.mu.Lock()
	defer ov.mu.Unlock()
	return ov.affinityOK
}

func overlaySetVisibleForCapture(show bool) {
	// Only used when display affinity failed. ShowWindow is safe to
	// call cross-thread for visibility toggling.
	cmd := uintptr(swHide)
	if show {
		cmd = swShowNoActivate
	}
	for _, h := range overlayWindows() {
		if h != 0 {
			procShowWindow.Call(h, cmd)
		}
	}
}

func overlayWindows() []uintptr {
	return []uintptr{ovWin.frameTop, ovWin.frameBottom, ovWin.frameLeft,
		ovWin.frameRight, ovWin.pill, ovWin.halo, ovWin.ripple, ovWin.capsule}
}

func createOverlayWindow(hInstance uintptr, clickThrough bool) uintptr {
	ex := uintptr(wsExLayered | wsExToolWindow | wsExNoActivate | wsExTopMost)
	if clickThrough {
		ex |= wsExTransparent
	}
	className := utf16("MuseMEOverlayWindow")
	h, _, _ := procCreateWindowExW.Call(ex,
		uintptr(unsafe.Pointer(className)),
		uintptr(unsafe.Pointer(utf16("MuseME overlay"))),
		wsPopup, 0, 0, 10, 10, 0, 0, hInstance, 0)
	if h == 0 {
		return 0
	}
	// Exclude from screenshots/recordings; WDA_MONITOR (black in
	// capture) as fallback for older Windows.
	ok, _, _ := procSetWindowDisplayAffin.Call(h, wdaExcludeFromCapture)
	if ok == 0 {
		ok, _, _ = procSetWindowDisplayAffin.Call(h, wdaMonitor)
	}
	ov.mu.Lock()
	if ok != 0 {
		ov.affinityOK = true
	}
	ov.mu.Unlock()
	return h
}

func ensureOverlayWindows() bool {
	if ovWin.created {
		return true
	}
	ov.mu.Lock()
	broken := ov.broken
	ov.mu.Unlock()
	if broken {
		return false
	}
	hInstance, _, _ := procGetModuleHandleW.Call(0)
	className := utf16("MuseMEOverlayWindow")
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   syscall.NewCallback(overlayWndProc),
		hInstance:     hInstance,
		hCursor:       cursor,
		lpszClassName: className,
	}
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	ovWin.frameTop = createOverlayWindow(hInstance, true)
	ovWin.frameBottom = createOverlayWindow(hInstance, true)
	ovWin.frameLeft = createOverlayWindow(hInstance, true)
	ovWin.frameRight = createOverlayWindow(hInstance, true)
	ovWin.pill = createOverlayWindow(hInstance, false) // Stop must click
	ovWin.halo = createOverlayWindow(hInstance, true)
	ovWin.ripple = createOverlayWindow(hInstance, true)
	ovWin.capsule = createOverlayWindow(hInstance, true) // click-through, no focus
	for _, h := range overlayWindows() {
		if h == 0 {
			ov.mu.Lock()
			ov.broken = true
			ov.mu.Unlock()
			balloon("MuseME", "Screen-control overlay unavailable; control still works.")
			return false
		}
	}
	ovWin.created = true
	return true
}

func layoutOverlay() {
	w, h := screenSize()
	const swpNoActivate = 0x0010
	const swpNoZOrder = 0x0004
	pos := func(win uintptr, x, y, ww, hh int) {
		procSetWindowPos.Call(win, 0, uintptr(x), uintptr(y), uintptr(ww), uintptr(hh),
			swpNoActivate|swpNoZOrder)
	}
	pos(ovWin.frameTop, 0, 0, w, frameStrip)
	pos(ovWin.frameBottom, 0, h-frameStrip, w, frameStrip)
	pos(ovWin.frameLeft, 0, 0, frameStrip, h)
	pos(ovWin.frameRight, w-frameStrip, 0, frameStrip, h)
	pos(ovWin.pill, (w-pillW)/2, 14, pillW, pillH)
	pos(ovWin.capsule, -600, -600, 10, 10) // tick positions it; no flash at 0,0
}

// overlaySync runs on the message-loop thread.
func overlaySync() {
	active, _ := controlActive()
	ov.mu.Lock()
	visible, fadingOut := ov.visible, ov.fadingOut
	ov.mu.Unlock()
	if active && (!visible || fadingOut) {
		if !ensureOverlayWindows() {
			return
		}
		layoutOverlay()
		for _, h := range overlayWindows() {
			procShowWindow.Call(h, swShowNoActivate)
		}
		ov.mu.Lock()
		ov.visible = true
		ov.fadingOut = false
		if ov.fade < 0.05 {
			ov.fade = 0.05
		}
		ov.mu.Unlock()
		procSetTimer.Call(hwnd, overlayTimerID, 50, 0)
		overlayTick()
	} else if !active && visible && !fadingOut {
		ov.mu.Lock()
		ov.fadingOut = true
		ov.mu.Unlock()
		procSetTimer.Call(hwnd, overlayTimerID, 50, 0)
	}
}

func overlayHideNow() {
	for _, h := range overlayWindows() {
		if h != 0 {
			procShowWindow.Call(h, swHide)
		}
	}
	procKillTimer.Call(hwnd, overlayTimerID)
	ov.mu.Lock()
	ov.visible = false
	ov.fadingOut = false
	ov.fade = 0
	ov.capFade = 0
	ov.capInit = false
	ov.hasView = false
	ov.mu.Unlock()
}

// --- canvas: premultiplied BGRA DIB + GDI text -------------------------------

type canvas struct {
	w, h  int
	dc    uintptr
	bmp   uintptr
	old   uintptr
	bits  []byte
	alpha []byte
}

func newCanvas(w, h int) *canvas {
	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return nil
	}
	defer procReleaseDC.Call(0, screenDC)
	dc, _, _ := procCreateCompatibleDC.Call(screenDC)
	if dc == 0 {
		return nil
	}
	bmi := bitmapInfo{header: bitmapInfoHeader{
		size:  uint32(unsafe.Sizeof(bitmapInfoHeader{})),
		width: int32(w), height: -int32(h),
		planes: 1, bitCount: 32, compression: 0,
	}}
	var bitsPtr unsafe.Pointer
	bmp, _, _ := procCreateDIBSection.Call(screenDC,
		uintptr(unsafe.Pointer(&bmi)), 0,
		uintptr(unsafe.Pointer(&bitsPtr)), 0, 0)
	if bmp == 0 || bitsPtr == nil {
		procDeleteDC.Call(dc)
		return nil
	}
	old, _, _ := procSelectObject.Call(dc, bmp)
	bits := unsafe.Slice((*byte)(bitsPtr), w*h*4)
	for i := range bits {
		bits[i] = 0
	}
	return &canvas{w: w, h: h, dc: dc, bmp: bmp, old: old, bits: bits}
}

func (c *canvas) close() {
	procSelectObject.Call(c.dc, c.old)
	procDeleteObject.Call(c.bmp)
	procDeleteDC.Call(c.dc)
}

// setPx writes premultiplied BGRA.
func (c *canvas) setPx(x, y int, r, g, b, a uint8) {
	if x < 0 || y < 0 || x >= c.w || y >= c.h {
		return
	}
	i := (y*c.w + x) * 4
	af := float64(a) / 255
	c.bits[i+0] = uint8(float64(b) * af)
	c.bits[i+1] = uint8(float64(g) * af)
	c.bits[i+2] = uint8(float64(r) * af)
	c.bits[i+3] = a
}

func (c *canvas) roundedRect(x0, y0, x1, y1, radius int, r, g, b, a uint8) {
	for y := y0; y < y1; y++ {
		for x := x0; x < x1; x++ {
			// distance to inner rect for corner rounding + AA edge
			cx := math.Max(float64(x0+radius-x), math.Max(0, float64(x-(x1-radius-1))))
			cy := math.Max(float64(y0+radius-y), math.Max(0, float64(y-(y1-radius-1))))
			d := math.Hypot(cx, cy)
			if d <= float64(radius) {
				alpha := a
				if d > float64(radius)-1 {
					alpha = uint8(float64(a) * (float64(radius) - d))
				}
				c.setPx(x, y, r, g, b, alpha)
			}
		}
	}
}

func (c *canvas) disc(cx, cy, radius float64, r, g, b, a uint8) {
	for y := int(cy - radius - 1); y <= int(cy+radius+1); y++ {
		for x := int(cx - radius - 1); x <= int(cx+radius+1); x++ {
			d := math.Hypot(float64(x)-cx, float64(y)-cy)
			if d <= radius {
				alpha := a
				if d > radius-1 {
					alpha = uint8(float64(a) * (radius - d))
				}
				c.setPx(x, y, r, g, b, alpha)
			}
		}
	}
}

func (c *canvas) ring(cx, cy, radius, stroke float64, r, g, b, a uint8) {
	outer := radius + stroke/2
	for y := int(cy - outer - 1); y <= int(cy+outer+1); y++ {
		for x := int(cx - outer - 1); x <= int(cx+outer+1); x++ {
			d := math.Abs(math.Hypot(float64(x)-cx, float64(y)-cy) - radius)
			if d <= stroke/2 {
				alpha := a
				if d > stroke/2-1 {
					alpha = uint8(float64(a) * (stroke/2 - d))
				}
				c.setPx(x, y, r, g, b, alpha)
			}
		}
	}
}

// text draws with GDI; alpha plane is saved/restored because GDI text
// does not maintain per-pixel alpha (text sits on opaque shapes here).
func (c *canvas) text(s string, x, y, w, h, px int, bold bool, r, g, b uint8, alignRight, center bool) {
	weight := 400
	if bold {
		weight = 600
	}
	flags := uintptr(0x0020 | 0x0004 | 0x0800) // SINGLELINE|VCENTER|NOPREFIX
	if alignRight {
		flags |= 0x0002 // DT_RIGHT
	} else if center {
		flags |= 0x0001 // DT_CENTER
	}
	c.textEx(s, x, y, w, h, px, weight, "Segoe UI", r, g, b, flags)
}

// textEx is text with explicit font family/weight and DrawText flags
// (approval popup: Consolas code block, emoji glyph, wrapping).
func (c *canvas) textEx(s string, x, y, w, h, px, weight int, family string, r, g, b uint8, flags uintptr) {
	c.alpha = make([]byte, c.w*c.h)
	for i := range c.alpha {
		c.alpha[i] = c.bits[i*4+3]
	}
	font, _, _ := procCreateFontW.Call(
		uintptr(-px), 0, 0, 0, uintptr(weight), 0, 0, 0,
		1 /* DEFAULT_CHARSET */, 0, 0, 5 /* CLEARTYPE_QUALITY */, 0,
		uintptr(unsafe.Pointer(utf16(family))))
	oldFont, _, _ := procSelectObject.Call(c.dc, font)
	procSetBkMode.Call(c.dc, 1) // TRANSPARENT
	procSetTextColor.Call(c.dc, uintptr(uint32(r)|uint32(g)<<8|uint32(b)<<16))
	rc := rect{int32(x), int32(y), int32(x + w), int32(y + h)}
	procDrawTextW.Call(c.dc, uintptr(unsafe.Pointer(utf16(s))), uintptr(^uint(0)),
		uintptr(unsafe.Pointer(&rc)), flags)
	procSelectObject.Call(c.dc, oldFont)
	procDeleteObject.Call(font)
	for i, a := range c.alpha {
		// Restore alpha; where shape was opaque keep GDI RGB as-is,
		// where transparent clear RGB so premultiply stays valid.
		c.bits[i*4+3] = a
		if a == 0 {
			c.bits[i*4+0], c.bits[i*4+1], c.bits[i*4+2] = 0, 0, 0
		}
	}
}

func (c *canvas) present(win uintptr, x, y int, fade float64) {
	screenDC, _, _ := procGetDC.Call(0)
	if screenDC == 0 {
		return
	}
	defer procReleaseDC.Call(0, screenDC)
	dst := point{int32(x), int32(y)}
	sz := size{int32(c.w), int32(c.h)}
	src := point{0, 0}
	blend := blendFunc{op: acSrcOver, alpha: uint8(255 * fade), format: acSrcAlpha}
	procUpdateLayeredWindow.Call(win, screenDC,
		uintptr(unsafe.Pointer(&dst)), uintptr(unsafe.Pointer(&sz)),
		c.dc, uintptr(unsafe.Pointer(&src)), 0,
		uintptr(unsafe.Pointer(&blend)), ulwAlpha)
}

// --- rendering ---------------------------------------------------------------

type rgb struct{ r, g, b uint8 }

var (
	colRed   = rgb{229, 72, 77} // danger semantics only
	colAmber = rgb{224, 164, 88}
	colWhite = rgb{255, 255, 255}
)

func accentColor(paused bool) rgb {
	if paused {
		return colAmber
	}
	return colRed
}

func renderFrameStrip(win uintptr, x, y, w, h int, edge int, col rgb, pulse, fade float64) {
	// edge: 0 top, 1 bottom, 2 left, 3 right (glow falls inward)
	c := newCanvas(w, h)
	if c == nil {
		return
	}
	defer c.close()
	for yy := 0; yy < h; yy++ {
		for xx := 0; xx < w; xx++ {
			var d int
			switch edge {
			case 0:
				d = yy
			case 1:
				d = h - 1 - yy
			case 2:
				d = xx
			case 3:
				d = w - 1 - xx
			}
			var a float64
			if d < 5 {
				a = 255
			} else {
				t := float64(d-5) / float64(frameStrip-5)
				a = 200 * (1 - t) * (1 - t)
			}
			c.setPx(xx, yy, col.r, col.g, col.b, uint8(a*pulse))
		}
	}
	c.present(win, x, y, fade)
}

func overlayTick() {
	ov.mu.Lock()
	if !ov.visible {
		ov.mu.Unlock()
		return
	}
	fadingOut := ov.fadingOut
	if fadingOut {
		ov.fade -= 0.18
		if ov.fade <= 0 {
			ov.mu.Unlock()
			overlayHideNow()
			return
		}
	} else if ov.fade < 1 {
		ov.fade += 0.15
		if ov.fade > 1 {
			ov.fade = 1
		}
	}
	fade := ov.fade
	rippleX, rippleY, rippleStart := ov.rippleX, ov.rippleY, ov.rippleStart
	ov.mu.Unlock()

	active, until := controlActive()
	if !active && !fadingOut {
		ov.mu.Lock()
		ov.fadingOut = true
		ov.mu.Unlock()
		return
	}
	now := time.Now()
	st.mu.Lock()
	paused := now.Before(st.localPauseUntil)
	pauseUntil := st.localPauseUntil
	st.mu.Unlock()
	ov.tracker.SetPaused(paused, now)
	view, hasView := ov.tracker.Snapshot(now)
	looking := hasView && view.State == activity.Looking

	sw, sh := screenSize()
	col := accentColor(paused)
	pulse := 0.78 + 0.22*math.Sin(float64(now.UnixMilli())/1600*2*math.Pi)
	if paused {
		pulse = 0.85
	}
	if looking {
		pulse = 1.0
		col = rgb{255, 120, 110}
	}
	renderFrameStrip(ovWin.frameTop, 0, 0, sw, frameStrip, 0, col, pulse, fade)
	renderFrameStrip(ovWin.frameBottom, 0, sh-frameStrip, sw, frameStrip, 1, col, pulse, fade)
	renderFrameStrip(ovWin.frameLeft, 0, 0, frameStrip, sh, 2, col, pulse, fade)
	renderFrameStrip(ovWin.frameRight, sw-frameStrip, 0, frameStrip, sh, 3, col, pulse, fade)

	// Pill.
	var pt point
	procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
	pillX, pillY := (sw-pillW)/2, 14
	sr := stopRect()
	hover := int(pt.x) >= pillX+int(sr.left) && int(pt.x) < pillX+int(sr.right) &&
		int(pt.y) >= pillY+int(sr.top) && int(pt.y) < pillY+int(sr.bottom)
	ov.mu.Lock()
	ov.hoverStop = hover
	ov.mu.Unlock()

	c := newCanvas(pillW, pillH)
	if c != nil {
		c.roundedRect(0, 0, pillW, pillH, pillH/2, 11, 33, 56, 238)
		c.ring(30, pillH/2, 13, 1.5, col.r, col.g, col.b, 90)
		dotR := 6 + 1.6*math.Sin(float64(now.UnixMilli())/700*2*math.Pi)
		if paused {
			dotR = 6
		}
		c.disc(30, pillH/2, dotR, col.r, col.g, col.b, 255)
		main := "Muse is controlling your screen"
		sub := ""
		switch {
		case paused:
			main = "Paused — your input"
			sub = fmt.Sprintf("Resuming in %ds · move mouse to keep control",
				int(time.Until(pauseUntil).Seconds())+1)
		case hasView:
			sub = activity.TruncateLabel(fmt.Sprintf("%s (%s) · %s",
				view.State.Title(), activity.FormatElapsed(view.Elapsed),
				view.Label), 52)
		}
		if sub == "" {
			c.text(main, 54, 0, 360, pillH, 19, true, 255, 255, 255, false, false)
		} else {
			c.text(main, 54, 6, 360, 30, 18, true, 255, 255, 255, false, false)
			c.text(sub, 54, 34, 360, 26, 15, false, 169, 194, 216, false, false)
		}
		remain := time.Until(until)
		if remain < 0 {
			remain = 0
		}
		count := fmt.Sprintf("%d:%02d", int(remain.Minutes()), int(remain.Seconds())%60)
		cr, cg, cb := uint8(210), uint8(228), uint8(245)
		if remain < 30*time.Second {
			cr, cg, cb = 255, 90, 80
		}
		c.text(count, pillW-190, 0, 62, pillH, 19, true, cr, cg, cb, true, false)
		stopCol := colRed
		if hover {
			stopCol = rgb{255, 90, 80}
		}
		c.roundedRect(int(sr.left), int(sr.top), int(sr.right), int(sr.bottom), 20,
			stopCol.r, stopCol.g, stopCol.b, 255)
		c.text("■ Stop", int(sr.left), int(sr.top), int(sr.right-sr.left),
			int(sr.bottom-sr.top), 18, true, 255, 255, 255, false, true)
		c.present(ovWin.pill, pillX, pillY, fade)
		c.close()
	}

	// Cursor halo.
	hc := newCanvas(haloSize, haloSize)
	if hc != nil {
		hc.ring(haloSize/2, haloSize/2, 24, 3, col.r, col.g, col.b, 190)
		hc.disc(haloSize/2, haloSize/2, 3, col.r, col.g, col.b, 220)
		hc.present(ovWin.halo, int(pt.x)-haloSize/2, int(pt.y)-haloSize/2, fade)
		hc.close()
	}

	// Click ripple.
	if prog := float64(now.Sub(rippleStart)) / float64(420*time.Millisecond); prog >= 0 && prog <= 1 {
		rc := newCanvas(rippleSize, rippleSize)
		if rc != nil {
			rc.ring(rippleSize/2, rippleSize/2, 12+62*prog, 4,
				col.r, col.g, col.b, uint8(230*(1-prog)))
			rc.present(ovWin.ripple, rippleX-rippleSize/2, rippleY-rippleSize/2, fade)
			rc.close()
		}
		procShowWindow.Call(ovWin.ripple, swShowNoActivate)
	} else {
		procShowWindow.Call(ovWin.ripple, swHide)
	}

	// Activity capsule: follows the cursor with eased lag, flips
	// near edges, avoids the pill, fades in/out. Click-through and
	// capture-excluded like every overlay window; a render failure
	// here never affects control.
	renderCapsule(view, hasView, int(pt.x), int(pt.y), sw, sh,
		&activity.Rect{X: pillX, Y: pillY, W: pillW, H: pillH}, col, fade, now)
}

// renderCapsule draws one capsule frame. Runs on the message-loop
// thread (overlayTick). Primary monitor, physical pixels.
func renderCapsule(view activity.View, hasView bool, cursorX, cursorY, sw, sh int,
	pill *activity.Rect, col rgb, fade float64, now time.Time) {
	ov.mu.Lock()
	dt := now.Sub(ov.lastTick)
	ov.lastTick = now
	if dt < 16*time.Millisecond {
		dt = 16 * time.Millisecond
	} else if dt > 100*time.Millisecond {
		dt = 100 * time.Millisecond
	}
	if hasView {
		ov.lastView, ov.hasView = view, true
		if ov.capFade < 1 {
			ov.capFade += 0.2
			if ov.capFade > 1 {
				ov.capFade = 1
			}
		}
	} else if ov.capFade > 0 {
		ov.capFade -= 0.2
		if ov.capFade < 0 {
			ov.capFade = 0
		}
	}
	show := ov.hasView && ov.capFade > 0.02
	draw := ov.lastView
	capFade := ov.capFade
	ov.mu.Unlock()
	if !show {
		procShowWindow.Call(ovWin.capsule, swHide)
		ov.mu.Lock()
		ov.capInit = false
		ov.mu.Unlock()
		return
	}
	capW := activity.CapsuleWidth(draw.Label)
	if hasView {
		tx, ty := activity.Place(cursorX, cursorY, sw, sh, capW, capsuleH, pill)
		ov.mu.Lock()
		if !ov.capInit {
			ov.capX, ov.capY, ov.capInit = float64(tx), float64(ty), true
		} else {
			ov.capX = activity.Ease(ov.capX, float64(tx), dt)
			ov.capY = activity.Ease(ov.capY, float64(ty), dt)
		}
		ov.mu.Unlock()
	}
	ov.mu.Lock()
	x, y := int(ov.capX+0.5), int(ov.capY+0.5)
	ov.mu.Unlock()

	c := newCanvas(capW, capsuleH)
	if c == nil {
		return // non-fatal: capsule skipped this frame
	}
	defer c.close()
	// Accent border + dark body.
	c.roundedRect(0, 0, capW, capsuleH, capsuleH/2, col.r, col.g, col.b, 210)
	c.roundedRect(2, 2, capW-2, capsuleH-2, capsuleH/2-2, 11, 33, 56, 242)
	// Spinner: fading dot trail, amber while paused (col carries it).
	for i := 0; i < activity.SpinnerDots; i++ {
		angle, alpha := activity.SpinnerDot(i, now)
		c.disc(29+11*math.Cos(angle), capsuleH/2+11*math.Sin(angle), 3,
			col.r, col.g, col.b, uint8(255*alpha))
	}
	head := fmt.Sprintf("%s (%s)", draw.State.Title(),
		activity.FormatElapsed(draw.Elapsed))
	c.text(head, 54, 5, capW-66, 27, 17, true, 255, 255, 255, false, false)
	label := activity.TruncateLabel(draw.Label, (capW-66)/7)
	c.text(label, 54, 31, capW-66, 24, 15, false, 195, 195, 205, false, false)
	c.present(ovWin.capsule, x, y, fade*capFade)
	procShowWindow.Call(ovWin.capsule, swShowNoActivate)
}

func overlayWndProc(h uintptr, message uint32, wParam, lParam uintptr) uintptr {
	if h == ovWin.pill {
		switch message {
		case wmNCHitTest:
			// Click-through everywhere except the Stop segment.
			var pt point
			procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
			var wr rect
			procGetWindowRect.Call(h, uintptr(unsafe.Pointer(&wr)))
			sr := stopRect()
			x, y := int(pt.x-wr.left), int(pt.y-wr.top)
			if x >= int(sr.left) && x < int(sr.right) && y >= int(sr.top) && y < int(sr.bottom) {
				return htClient
			}
			return uintptr(^uintptr(0)) // HTTRANSPARENT (-1)
		case wmLButtonDown, wmLButtonUp:
			if message == wmLButtonUp {
				// Human pressed Stop: end session immediately.
				clearControl()
				updateTrayIcon()
				notifyAgentControlStop()
				balloon("MuseME", "Screen control stopped.")
				overlaySync()
			}
			return 0
		}
	}
	ret, _, _ := procDefWindowProcW.Call(h, uintptr(message), wParam, lParam)
	return ret
}
