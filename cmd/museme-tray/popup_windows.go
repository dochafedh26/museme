//go:build windows

// Modern approval popup: replaces the old Win32 MessageBox
// consent dialogs with a custom dark card in the same visual language
// as the screen-control overlay pill — rounded corners, accent
// icon in a tinted circle, monospace code block, metadata rows,
// countdown bar to auto-deny, and modern buttons.
//
// Anti-click-through is a design requirement (users click Yes by
// habit twice): Approve is never the default button, Enter is
// ignored, Esc denies, keyboard focus starts on Deny, and Approve
// stays disabled for the first 800ms with a progress fill while the
// human reads. Deny is always active.
//
// One reusable component serves every prompt type (sensitive exec,
// launch normal/elevated, exec_elevated, control_start, pairing
// confirmation, revoke confirmation); prompts
// serialize FIFO behind promptMu. If custom window creation fails
// for any reason, it falls back to the old MessageBox — the consent
// gate is never lost. Fixed dark theme, matching the overlay pill;
// Windows light/dark setting is intentionally not followed.
package main

import (
	"fmt"
	"math"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"museme/internal/popup"
)

var (
	procSetFocus           = user32.NewProc("SetFocus")
	procBringWindowToTop   = user32.NewProc("BringWindowToTop")
	procSetCapture         = user32.NewProc("SetCapture")
	procReleaseCapture     = user32.NewProc("ReleaseCapture")
	procSetCursor          = user32.NewProc("SetCursor")
	procGetDpiForWindow    = user32.NewProc("GetDpiForWindow")
	procAllowSetForeground = user32.NewProc("AllowSetForegroundWindow")
	procPeekMessageW       = user32.NewProc("PeekMessageW")
	procGetForegroundWin   = user32.NewProc("GetForegroundWindow")
	procGetWindowThreadPID = user32.NewProc("GetWindowThreadProcessId")
	procAttachThreadInput  = user32.NewProc("AttachThreadInput")
	procGetCurrentThreadID = kernel32.NewProc("GetCurrentThreadId")
)

const (
	wmPaint      = 0x000F
	wmClose      = 0x0010
	wmKeyDown    = 0x0100
	wmMouseMove  = 0x0200
	wmSetCursor  = 0x0020
	popupTimerID = 77
	vkEscape     = 0x1B
	vkTab        = 0x09
	vkReturn     = 0x0D
	vkSpace      = 0x20
	idcHand      = 32649
	dtWordBreak  = 0x0010
	dtNoPrefix   = 0x0800
	dtSingleLine = 0x0020
	dtVCenter    = 0x0004
	dtCenter     = 0x0001
	dtRight      = 0x0002
	dtEllipsis   = 0x8000 // DT_END_ELLIPSIS
)

type promptMeta struct{ label, value string }

type promptSpec struct {
	title        string
	subtitle     string // muted line under title (category/reason)
	body         string // explanation paragraph, wrapped
	code         string // monospace block (command/path), may be ""
	meta         []promptMeta
	warning      string // accent-tinted warning line, may be ""
	approveLabel string
	denyLabel    string // default "Deny"
	glyph        string
	accent       rgb
	timeout      time.Duration // countdown to auto-deny
	// Fallback MessageBox content if the custom window fails.
	fallbackText  string
	fallbackTitle string
}

var (
	colBlue  = rgb{10, 132, 255}
	colCard  = rgb{30, 30, 34}
	colCode  = rgb{18, 18, 21}
	colMuted = rgb{168, 168, 180}
	colFaint = rgb{120, 120, 132}
)

// --- Prompt UI thread + watchdog (stuck-popup fix) ---------------------------
//
// Root cause of the 2026-12-21 stuck popup: prompts ran on arbitrary
// goroutines (each LockOSThread-ing a possibly different OS thread),
// decide() called PostQuitMessage which poisoned the reused thread's
// queue for the next prompt, and the 30ms full software re-render
// could starve the message loop until clicks/Esc/countdown all died
// with the window still on screen.
//
// Fix: ONE dedicated UI thread owns every popup window for the life
// of the tray. Callers enqueue FIFO and wait on a reply channel. The
// pump heartbeats every timer tick; a watchdog force-denies (hide
// window, balloon, log, fresh UI thread) if the loop stalls >5s, so
// a dead popup can never block the human or the agent again.

type promptRequest struct {
	spec  promptSpec
	reply chan bool
}

var (
	promptQ       popup.Queue[*promptRequest]
	promptNotify  = make(chan struct{}, 1)
	promptUIAlive atomic.Bool
	promptGen     atomic.Int64
	promptActive  atomic.Bool
	promptStartNs atomic.Int64
	promptBeatNs  atomic.Int64
	promptHwnd    atomic.Uintptr
)

func popupLog(format string, args ...any) {
	line := time.Now().Format("2006-01-02 15:04:05") + " " +
		fmt.Sprintf(format, args...) + "\n"
	f, err := os.OpenFile(filepath.Join(trayDir, "popup.log"),
		os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return
	}
	_, _ = f.WriteString(line)
	_ = f.Close()
}

func promptBeat() { promptBeatNs.Store(time.Now().UnixNano()) }

// ensurePromptUI starts the dedicated UI thread if none is alive.
func ensurePromptUI() {
	if promptUIAlive.CompareAndSwap(false, true) {
		gen := promptGen.Add(1)
		go promptUILoop(gen)
	}
}

// promptUILoop is the single thread that creates/pumps every popup.
func promptUILoop(gen int64) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		// Only the current generation may mark the UI dead; a
		// watchdog-replaced loop exiting late must not kill its
		// replacement's liveness flag.
		if promptGen.Load() == gen {
			promptUIAlive.Store(false)
		}
	}()
	for {
		if promptGen.Load() != gen {
			return // replaced by watchdog; never stack popups
		}
		req, ok := promptQ.Pop()
		if !ok {
			<-promptNotify
			continue
		}
		promptActive.Store(true)
		promptStartNs.Store(time.Now().UnixNano())
		promptBeat()
		approved := showPromptOnUI(req.spec)
		promptActive.Store(false)
		promptHwnd.Store(0)
		req.reply <- approved
	}
}

func showPromptOnUI(spec promptSpec) bool {
	if ok, decided := showPromptCustom(spec); decided {
		return ok
	}
	// Custom window unavailable: never lose the consent gate.
	ret := messageBox(spec.fallbackText, spec.fallbackTitle,
		mbYesNo|mbIconWarning|mbSetForeground|mbTopMost)
	return ret == idYes
}

// showPrompt enqueues FIFO and blocks until the human decides, the
// countdown auto-denies, or the watchdog force-denies a stalled loop.
// Returns true only on explicit Approve.
func showPrompt(spec promptSpec) bool {
	ensurePromptUI()
	req := &promptRequest{spec: spec, reply: make(chan bool, 1)}
	promptQ.Push(req)
	select {
	case promptNotify <- struct{}{}:
	default:
	}
	// Overall deadline: queue wait + prompt timeout + grace. The
	// countdown inside the popup is the normal auto-deny; this is
	// the last-resort bound so a caller can never hang forever.
	deadline := time.Now().Add(spec.timeout + 10*time.Minute)
	tick := time.NewTicker(500 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case approved := <-req.reply:
			return approved
		case now := <-tick.C:
			start := time.Unix(0, promptStartNs.Load())
			beat := time.Unix(0, promptBeatNs.Load())
			if popup.Stalled(promptActive.Load(), start, beat, now) {
				popupLog("watchdog: popup loop stalled >%s, force-deny %q",
					popup.StallThreshold, spec.title)
				balloon("MuseME", "Approval popup stopped responding and was denied. Tray restarted its popup thread.")
				if h := promptHwnd.Load(); h != 0 {
					procPostMessageW.Call(h, wmClose, 0, 0)
					procShowWindow.Call(h, 0) // SW_HIDE, cross-thread safe
				}
				// Retire the stuck UI thread; next prompt gets a
				// fresh one. Generation check stops the old loop
				// from ever showing another popup (no stacking).
				promptGen.Add(1)
				promptUIAlive.Store(false)
				promptActive.Store(false)
				ensurePromptUI()
				return false
			}
			if now.After(deadline) {
				popupLog("watchdog: prompt %q exceeded overall deadline, force-deny", spec.title)
				return false
			}
		}
	}
}

type promptState struct {
	spec     promptSpec
	hwnd     uintptr
	scale    float64
	winW     int
	winH     int
	winX     int
	winY     int
	margin   int
	start    time.Time
	deadline time.Time
	decided  bool
	result   bool
	hover    int // -1 none, 0 deny, 1 approve
	pressed  int
	focus    int // 0 deny (initial), 1 approve
	denyRect rect
	apprRect rect
	codeText string
	bodyText string
	lastSec  int // last rendered countdown second (render throttle)
}

var (
	promptCur   *promptState
	promptClass sync.Once
	classOK     bool
)

func (p *promptState) s(v float64) int { return int(v*p.scale + 0.5) }

// layout computes window size and button rects from content. Code and
// body are pre-wrapped with the pure helpers so height is exact.
func (p *promptState) layout() {
	sw, sh := screenSize()
	p.margin = p.s(28)
	cardW := p.s(560)
	if cardW > sw-p.s(40) {
		cardW = sw - p.s(40)
	}
	innerW := cardW - p.s(48)
	// Monospace advance ~0.55em at 14px; body ~0.48em at 15px.
	codeChars := int(float64(innerW-p.s(28)) / (14 * p.scale * 0.55))
	bodyChars := int(float64(innerW) / (15 * p.scale * 0.48))
	codeLines := popup.CapLines(popup.Wrap(p.spec.code, codeChars), 10)
	p.codeText = strings.Join(codeLines, "\n")
	bodyLines := popup.CapLines(popup.Wrap(p.spec.body, bodyChars), 6)
	p.bodyText = strings.Join(bodyLines, "\n")

	h := p.s(24) + p.s(52) // top pad + header
	if p.spec.subtitle != "" {
		h += p.s(22)
	}
	h += p.s(10)
	if len(bodyLines) > 0 {
		h += len(bodyLines)*p.s(21) + p.s(12)
	}
	if p.spec.code != "" {
		h += len(codeLines)*p.s(20) + p.s(28) + p.s(12)
	}
	h += len(p.spec.meta) * p.s(22)
	if len(p.spec.meta) > 0 {
		h += p.s(8)
	}
	if p.spec.warning != "" {
		h += p.s(24) + p.s(8)
	}
	h += p.s(16) + p.s(46) + p.s(24) // gap + buttons + bottom pad
	cardH := h
	if cardH > sh-p.s(60) {
		cardH = sh - p.s(60)
	}
	p.winW = cardW + 2*p.margin
	p.winH = cardH + 2*p.margin
	p.winX = (sw - p.winW) / 2
	p.winY = (sh - p.winH) / 2

	btnY := p.margin + cardH - p.s(24) - p.s(46)
	btnW := p.s(168)
	p.denyRect = rect{int32(p.margin + p.s(24)), int32(btnY),
		int32(p.margin + p.s(24) + btnW), int32(btnY + p.s(46))}
	p.apprRect = rect{int32(p.margin + cardW - p.s(24) - btnW), int32(btnY),
		int32(p.margin + cardW - p.s(24)), int32(btnY + p.s(46))}
}

func showPromptCustom(spec promptSpec) (approved, decided bool) {
	// Runs ONLY on the dedicated prompt UI thread (promptUILoop
	// holds LockOSThread). Drain any stale WM_QUIT a previous
	// prompt may have left in this thread's queue: a leftover quit
	// would make GetMessage return instantly and silently deny.
	var stale msg
	for {
		ret, _, _ := procPeekMessageW.Call(uintptr(unsafe.Pointer(&stale)),
			0, 0x0012, 0x0012, 1) // WM_QUIT, PM_REMOVE
		if ret == 0 {
			break
		}
	}
	promptBeat()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	promptClass.Do(func() {
		cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
		wc := wndClassEx{
			cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
			lpfnWndProc:   syscall.NewCallback(promptWndProc),
			hInstance:     hInstance,
			hCursor:       cursor,
			lpszClassName: utf16("MuseMEPromptWindow"),
		}
		ret, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		classOK = ret != 0
	})
	if !classOK {
		return false, false
	}

	p := &promptState{spec: spec, hover: -1, pressed: -1, focus: 0, scale: 1}
	// DPI: process is DPI-aware; scale from the primary monitor via
	// a probe window is overkill — GetDpiForWindow needs an HWND, so
	// create at scale 1, read DPI, relayout before showing.
	p.layout()
	ex := uintptr(wsExLayered | wsExToolWindow | wsExTopMost)
	h, _, _ := procCreateWindowExW.Call(ex,
		uintptr(unsafe.Pointer(utf16("MuseMEPromptWindow"))),
		uintptr(unsafe.Pointer(utf16(spec.title))),
		wsPopup, uintptr(p.winX), uintptr(p.winY),
		uintptr(p.winW), uintptr(p.winH), 0, 0, hInstance, 0)
	if h == 0 {
		return false, false
	}
	p.hwnd = h
	promptHwnd.Store(h)
	if dpi, _, _ := procGetDpiForWindow.Call(h); dpi >= 72 && dpi <= 480 {
		p.scale = float64(dpi) / 96
		p.layout()
		const swpNoZOrder = 0x0004
		procSetWindowPos.Call(h, 0, uintptr(p.winX), uintptr(p.winY),
			uintptr(p.winW), uintptr(p.winH), swpNoZOrder)
	}
	p.start = time.Now()
	p.deadline = p.start.Add(spec.timeout)
	promptCur = p
	defer func() { promptCur = nil }()

	procAllowSetForeground.Call(^uintptr(0)) // ASFW_ANY
	procShowWindow.Call(h, 5)                // SW_SHOW
	procBringWindowToTop.Call(h)
	// Foreground lock can leave keyboard focus elsewhere (Esc dead)
	// when the tray was not the foreground app: attach to the
	// current foreground thread's input queue while focusing.
	if fg, _, _ := procGetForegroundWin.Call(); fg != 0 && fg != h {
		fgThread, _, _ := procGetWindowThreadPID.Call(fg, 0)
		myThread, _, _ := procGetCurrentThreadID.Call()
		if fgThread != 0 && fgThread != myThread {
			procAttachThreadInput.Call(myThread, fgThread, 1)
			procSetForegroundWindow.Call(h)
			procSetFocus.Call(h)
			procAttachThreadInput.Call(myThread, fgThread, 0)
		} else {
			procSetForegroundWindow.Call(h)
			procSetFocus.Call(h)
		}
	} else {
		procSetForegroundWindow.Call(h)
		procSetFocus.Call(h)
	}
	// 100ms tick: heartbeat + countdown. Rendering is throttled in
	// the timer handler; the old 30ms full re-render could starve
	// input on slower machines.
	procSetTimer.Call(h, popupTimerID, 100, 0)
	p.lastSec = -1
	p.render()
	promptBeat()

	var m msg
	for {
		promptBeat()
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
		if p.decided {
			break
		}
	}
	if !p.decided {
		// Message loop died without a decision: deny, never approve.
		return false, true
	}
	return p.result, true
}

func (p *promptState) decide(approve bool) {
	if p.decided {
		return
	}
	if approve && !popup.ApproveEnabled(p.start, time.Now()) {
		return // anti-click-through guard still running
	}
	p.decided = true
	p.result = approve
	procKillTimer.Call(p.hwnd, popupTimerID)
	procDestroyWindow.Call(p.hwnd)
	// NO PostQuitMessage: it poisons this thread's queue and the
	// next prompt on the reused thread would silently auto-deny
	// (or worse). The pump loop exits on p.decided.
}

func inRect(r rect, x, y int) bool {
	return x >= int(r.left) && x < int(r.right) && y >= int(r.top) && y < int(r.bottom)
}

func promptWndProc(h uintptr, message uint32, wParam, lParam uintptr) uintptr {
	p := promptCur
	if p == nil || h != p.hwnd {
		ret, _, _ := procDefWindowProcW.Call(h, uintptr(message), wParam, lParam)
		return ret
	}
	switch message {
	case wmTimer:
		promptBeat()
		now := time.Now()
		if now.After(p.deadline) {
			p.decide(false) // auto-deny, identical to MessageBox timeout
			return 0
		}
		// Render only when something visible changed: countdown
		// second, guard progress, or fade-in. Full software
		// re-render every tick starved input (stuck popup).
		sec := int(time.Until(p.deadline).Seconds())
		if sec != p.lastSec || !popup.ApproveEnabled(p.start, now) ||
			now.Sub(p.start) < 200*time.Millisecond {
			p.lastSec = sec
			p.render()
		}
		return 0
	case wmPaint:
		p.render()
		return 0
	case wmClose:
		p.decide(false)
		return 0
	case wmSetCursor:
		var pt point
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		x, y := int(pt.x)-p.winX, int(pt.y)-p.winY
		if inRect(p.denyRect, x, y) || inRect(p.apprRect, x, y) {
			hand, _, _ := procLoadCursorW.Call(0, idcHand)
			procSetCursor.Call(hand)
			return 1
		}
	case wmMouseMove:
		x := int(int16(lParam & 0xffff))
		y := int(int16((lParam >> 16) & 0xffff))
		hover := -1
		if inRect(p.denyRect, x, y) {
			hover = 0
		} else if inRect(p.apprRect, x, y) {
			hover = 1
		}
		if hover != p.hover {
			p.hover = hover
			p.render()
		}
		return 0
	case wmLButtonDown:
		x := int(int16(lParam & 0xffff))
		y := int(int16((lParam >> 16) & 0xffff))
		if inRect(p.denyRect, x, y) {
			p.pressed, p.focus = 0, 0
		} else if inRect(p.apprRect, x, y) {
			p.pressed, p.focus = 1, 1
		}
		procSetCapture.Call(h)
		p.render()
		return 0
	case wmLButtonUp:
		x := int(int16(lParam & 0xffff))
		y := int(int16((lParam >> 16) & 0xffff))
		procReleaseCapture.Call()
		pressed := p.pressed
		p.pressed = -1
		if pressed == 0 && inRect(p.denyRect, x, y) {
			p.decide(false)
		} else if pressed == 1 && inRect(p.apprRect, x, y) {
			p.decide(true) // guard inside decide()
		} else {
			p.render()
		}
		return 0
	case wmKeyDown:
		switch wParam {
		case vkEscape:
			p.decide(false)
		case vkTab:
			p.focus = 1 - p.focus
			p.render()
		case vkSpace:
			p.decide(p.focus == 1)
		case vkReturn:
			// Enter intentionally ignored: Approve must be a
			// deliberate click (or Tab+Space), never a habit key.
		}
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(h, uintptr(message), wParam, lParam)
	return ret
}

func tint(c rgb, f float64) rgb {
	return rgb{uint8(float64(c.r) * f), uint8(float64(c.g) * f), uint8(float64(c.b) * f)}
}

func lighten(c rgb, f float64) rgb {
	mix := func(v uint8) uint8 {
		return uint8(float64(v) + (255-float64(v))*f)
	}
	return rgb{mix(c.r), mix(c.g), mix(c.b)}
}

func (p *promptState) render() {
	c := newCanvas(p.winW, p.winH)
	if c == nil {
		return
	}
	defer c.close()
	now := time.Now()
	m := p.margin
	cardW, cardH := p.winW-2*m, p.winH-2*m
	acc := p.spec.accent

	// Drop shadow: stacked translucent rounded rects, offset down.
	for i := 10; i >= 1; i-- {
		c.roundedRect(m-i, m-i+p.s(6), m+cardW+i, m+cardH+i+p.s(6),
			p.s(18)+i, 0, 0, 0, uint8(14))
	}
	// Card + subtle border.
	c.roundedRect(m, m, m+cardW, m+cardH, p.s(18), colCard.r, colCard.g, colCard.b, 255)
	c.ring(float64(m+cardW/2), float64(m+cardH/2), 0, 0, 0, 0, 0, 0) // no-op keep
	border := rgb{58, 58, 66}
	for x := m + p.s(18); x < m+cardW-p.s(18); x++ {
		c.setPx(x, m, border.r, border.g, border.b, 255)
		c.setPx(x, m+cardH-1, border.r, border.g, border.b, 255)
	}
	for y := m + p.s(18); y < m+cardH-p.s(18); y++ {
		c.setPx(m, y, border.r, border.g, border.b, 255)
		c.setPx(m+cardW-1, y, border.r, border.g, border.b, 255)
	}

	// Countdown bar across the card top, red under 10s.
	frac := popup.RemainingFraction(p.start, p.deadline, now)
	barCol := acc
	if time.Until(p.deadline) < 10*time.Second {
		barCol = colRed
	}
	barW := int(float64(cardW-p.s(36)) * frac)
	c.roundedRect(m+p.s(18), m+p.s(10), m+p.s(18)+barW, m+p.s(14), p.s(2),
		barCol.r, barCol.g, barCol.b, 255)

	x := m + p.s(24)
	y := m + p.s(24)
	// Accent icon in tinted circle.
	ic := tint(acc, 0.22)
	c.disc(float64(x+p.s(26)), float64(y+p.s(26)), float64(p.s(26)), ic.r, ic.g, ic.b, 255)
	c.textEx(p.spec.glyph, x, y+p.s(4), p.s(52), p.s(44), p.s(26), 400,
		"Segoe UI Emoji", acc.r, acc.g, acc.b, dtSingleLine|dtVCenter|dtCenter|dtNoPrefix)
	// Title + countdown text.
	c.textEx(p.spec.title, x+p.s(66), y, cardW-p.s(66)-p.s(90), p.s(34),
		p.s(21), 600, "Segoe UI", 255, 255, 255, dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
	cd := popup.CountdownText(p.deadline, now)
	c.textEx(cd, m+cardW-p.s(84), y, p.s(60), p.s(34), p.s(16), 600,
		"Segoe UI", colFaint.r, colFaint.g, colFaint.b,
		dtSingleLine|dtVCenter|dtRight|dtNoPrefix)
	y += p.s(52)
	if p.spec.subtitle != "" {
		c.textEx(p.spec.subtitle, x+p.s(66), y-p.s(20), cardW-p.s(90), p.s(22),
			p.s(15), 400, "Segoe UI", colMuted.r, colMuted.g, colMuted.b,
			dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
	}
	y += p.s(10)

	innerW := cardW - p.s(48)
	if p.bodyText != "" {
		lines := strings.Count(p.bodyText, "\n") + 1
		c.textEx(p.bodyText, x, y, innerW, lines*p.s(21), p.s(15), 400,
			"Segoe UI", 225, 225, 232, dtWordBreak|dtNoPrefix)
		y += lines*p.s(21) + p.s(12)
	}
	if p.spec.code != "" {
		lines := strings.Count(p.codeText, "\n") + 1
		blockH := lines*p.s(20) + p.s(28)
		c.roundedRect(x, y, x+innerW, y+blockH, p.s(12),
			colCode.r, colCode.g, colCode.b, 255)
		// Accent edge stripe.
		c.roundedRect(x, y+p.s(10), x+p.s(4), y+blockH-p.s(10), p.s(2),
			acc.r, acc.g, acc.b, 255)
		c.textEx(p.codeText, x+p.s(16), y+p.s(14), innerW-p.s(28),
			lines*p.s(20), p.s(14), 400, "Consolas",
			210, 220, 235, dtNoPrefix)
		y += blockH + p.s(12)
	}
	for _, row := range p.spec.meta {
		c.textEx(row.label, x, y, p.s(150), p.s(22), p.s(13), 600,
			"Segoe UI", colFaint.r, colFaint.g, colFaint.b,
			dtSingleLine|dtVCenter|dtNoPrefix)
		c.textEx(row.value, x+p.s(150), y, innerW-p.s(150), p.s(22),
			p.s(14), 400, "Segoe UI", 225, 225, 232,
			dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
		y += p.s(22)
	}
	if len(p.spec.meta) > 0 {
		y += p.s(8)
	}
	if p.spec.warning != "" {
		wc := tint(acc, 0.18)
		c.roundedRect(x, y, x+innerW, y+p.s(24)+p.s(8), p.s(8), wc.r, wc.g, wc.b, 255)
		c.textEx(p.spec.warning, x+p.s(12), y, innerW-p.s(24), p.s(32),
			p.s(14), 600, "Segoe UI", lighten(acc, 0.35).r,
			lighten(acc, 0.35).g, lighten(acc, 0.35).b,
			dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
	}

	denyLabel := p.spec.denyLabel
	if denyLabel == "" {
		denyLabel = "Deny"
	}
	p.renderButton(c, p.denyRect, denyLabel, false, now)
	p.renderButton(c, p.apprRect, p.spec.approveLabel, true, now)

	// Fade + slight slide-in over ~150ms.
	prog := math.Min(1, float64(now.Sub(p.start))/float64(150*time.Millisecond))
	fade := 0.15 + 0.85*prog
	slide := int(float64(p.s(12)) * (1 - prog))
	c.present(p.hwnd, p.winX, p.winY+slide, fade)
}

func (p *promptState) renderButton(c *canvas, r rect, label string, approve bool, now time.Time) {
	x0, y0, x1, y1 := int(r.left), int(r.top), int(r.right), int(r.bottom)
	idx := 0
	if approve {
		idx = 1
	}
	hover := p.hover == idx
	pressed := p.pressed == idx
	acc := p.spec.accent
	if approve {
		bg := acc
		if hover {
			bg = lighten(acc, 0.12)
		}
		if pressed {
			bg = tint(acc, 0.85)
		}
		guard := popup.GuardFraction(p.start, now)
		if guard < 1 {
			bg = tint(acc, 0.45)
		}
		c.roundedRect(x0, y0, x1, y1, p.s(12), bg.r, bg.g, bg.b, 255)
		if guard < 1 {
			// Progress fill showing when Approve arms.
			fw := int(float64(x1-x0) * guard)
			c.roundedRect(x0, y1-p.s(5), x0+fw, y1, p.s(2), 255, 255, 255, 200)
		}
		tc := rgb{255, 255, 255}
		if guard < 1 {
			tc = rgb{200, 200, 205}
		}
		c.textEx(label, x0, y0, x1-x0, y1-y0, p.s(16), 600, "Segoe UI",
			tc.r, tc.g, tc.b, dtSingleLine|dtVCenter|dtCenter|dtNoPrefix)
	} else {
		bg := rgb{42, 42, 48}
		if hover {
			bg = rgb{54, 54, 62}
		}
		if pressed {
			bg = rgb{36, 36, 42}
		}
		c.roundedRect(x0, y0, x1, y1, p.s(12), bg.r, bg.g, bg.b, 255)
		for x := x0 + p.s(12); x < x1-p.s(12); x++ {
			c.setPx(x, y0, 80, 80, 92, 255)
			c.setPx(x, y1-1, 80, 80, 92, 255)
		}
		c.textEx(label, x0, y0, x1-x0, y1-y0, p.s(16), 600, "Segoe UI",
			235, 235, 240, dtSingleLine|dtVCenter|dtCenter|dtNoPrefix)
	}
	if p.focus == idx {
		// Focus ring (starts on Deny).
		fc := rgb{150, 180, 255}
		for x := x0 - 3; x < x1+3; x++ {
			c.setPx(x, y0-3, fc.r, fc.g, fc.b, 255)
			c.setPx(x, y1+2, fc.r, fc.g, fc.b, 255)
		}
		for y := y0 - 3; y < y1+3; y++ {
			c.setPx(x0-3, y, fc.r, fc.g, fc.b, 255)
			c.setPx(x1+2, y, fc.r, fc.g, fc.b, 255)
		}
	}
}
