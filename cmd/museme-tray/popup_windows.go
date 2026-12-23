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
// Flexible approval (v1.2): consent cards for agent-gated requests
// carry split options under the main buttons — Approve once
// (default) / session / always / 1 hour / next 5 uses, and Deny
// once (Esc) / deny always / deny+pause / ask later. Remembering
// options render disabled for never-remember categories (elevation,
// delete, git push, screen start, pairing, credential, outside
// roots, install). The 800ms guard covers every approve choice;
// Enter never approves. Update and revoke cards stay once-only
// (flexible=false), and the MessageBox fallback / balloon
// notification are once-only too.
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
	// flexible shows the split approve/deny options; rememberable
	// enables the remembering ones (exact-match rules).
	flexible     bool
	rememberable bool
	glyph        string
	accent       rgb
	timeout      time.Duration // countdown to auto-deny
	// Fallback MessageBox content if the custom window fails.
	fallbackText  string
	fallbackTitle string
}

var (
	colBlue  = rgb{34, 211, 238} // Theme A cyan (info accent)
	colCard  = rgb{11, 33, 56}
	colCode  = rgb{5, 13, 24}
	colMuted = rgb{169, 194, 216}
	colFaint = rgb{125, 155, 184}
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
	reply chan string // approval choice, e.g. "approve_once"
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
		choice := showPromptOnUI(req.spec)
		promptActive.Store(false)
		promptHwnd.Store(0)
		req.reply <- choice
	}
}

func showPromptOnUI(spec promptSpec) string {
	if choice, decided := showPromptCustom(spec); decided {
		return choice
	}
	// Custom window unavailable: never lose the consent gate.
	// MessageBox fallback is once-only: it cannot create rules.
	ret := messageBox(spec.fallbackText, spec.fallbackTitle,
		mbYesNo|mbIconWarning|mbSetForeground|mbTopMost)
	if ret == idYes {
		return "approve_once"
	}
	return "deny_once"
}

// showPrompt is the once-only boolean form (update, revoke,
// tray-local confirmations). Flexible consent cards use
// showPromptChoice.
func showPrompt(spec promptSpec) bool {
	return showPromptChoice(spec) == "approve_once"
}

// showPromptChoice enqueues FIFO and blocks until the human
// decides, the countdown auto-denies, or the watchdog force-denies
// a stalled loop. Returns the approval choice string; anything
// other than an explicit approve choice is a denial.
func showPromptChoice(spec promptSpec) string {
	ensurePromptUI()
	req := &promptRequest{spec: spec, reply: make(chan string, 1)}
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
		case choice := <-req.reply:
			return choice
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
				return "deny_once"
			}
			if now.After(deadline) {
				popupLog("watchdog: prompt %q exceeded overall deadline, force-deny", spec.title)
				return "deny_once"
			}
		}
	}
}

// promptButton is one clickable choice on the card. Approve
// choices are guard-disabled for the first 800ms; disabled buttons
// (remembering options on never-remember cards) never fire.
type promptButton struct {
	choice  string
	label   string
	approve bool
	enabled bool
	small   bool
	r       rect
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
	result   string // approval choice
	hover    int    // button index, -1 none
	pressed  int
	focus    int // button index; starts on Deny once (0)
	buttons  []promptButton
	// Caption Y positions for the split-option rows (flexible only).
	approveCapY int
	denyCapY    int
	dropdown    int // -1 none, 0 deny menu, 1 approve menu
	menu        []promptButton
	codeText    string
	bodyText    string
	metaLines   [][]string
	warningText string
	lastSec     int // last rendered countdown second (render throttle)
}

var (
	promptCur   *promptState
	promptClass sync.Once
	classOK     bool
)

func (p *promptState) s(v float64) int { return int(v*p.scale + 0.5) }

// Dropdowns overlay upward; reserving menu space made the card
// mostly empty (the v1.3.0 screenshot bug).
func (p *promptState) optionsHeight() int { return 0 }
func (p *promptState) layout() {
	sw, sh := screenSize()
	p.margin = p.s(24)
	cardW := p.s(520)
	if cardW > sw-p.s(32) {
		cardW = sw - p.s(32)
	}
	pad := p.s(28)
	innerW := cardW - 2*pad
	// Conservative char-width estimates: Consolas advance is
	// ~0.55em on paper, but font substitution / hinting at some
	// DPI scales renders wider, and an optimistic estimate clips
	// the tail of the command (v1.3.1 screenshot: "Get-Service
	// sshd" cut off). Budget 0.68em per code char and 0.56em per
	// body char so Wrap breaks early; render also enables
	// DT_WORDBREAK as a second line of defence.
	codeChars := popup.CharBudget(float64(innerW-p.s(32)), 13, p.scale, 0.68)
	bodyChars := popup.CharBudget(float64(innerW), 15, p.scale, 0.56)
	codeLines := popup.CapLines(popup.Wrap(p.spec.code, codeChars), 8)
	p.codeText = strings.Join(codeLines, "\n")
	bodyLines := popup.CapLines(popup.Wrap(p.spec.body, bodyChars), 6)
	p.bodyText = strings.Join(bodyLines, "\n")
	h := pad + p.s(48) + p.s(20)
	if len(bodyLines) > 0 {
		h += len(bodyLines)*p.s(22) + p.s(14)
	}
	if p.spec.code != "" {
		h += len(codeLines)*p.s(20) + p.s(32) + p.s(14)
	}
	// Meta values pre-wrapped to the value column (hard-breaking
	// long paths), capped at 2 lines with middle ellipsis, so
	// height matches what render draws at any DPI.
	p.metaLines = nil
	metaChars := popup.CharBudget(float64(innerW-p.s(140)), 13, p.scale, 0.68)
	for _, row := range p.spec.meta {
		val := row.value
		if r := []rune(val); len(r) > metaChars*2 {
			keep := metaChars - 1
			val = string(r[:keep]) + "…" + string(r[len(r)-keep:])
		}
		lines := popup.Wrap(val, metaChars)
		if len(lines) > 2 {
			lines = lines[:2]
		}
		p.metaLines = append(p.metaLines, lines)
		h += p.metaHeight(lines)
	}
	if len(p.spec.meta) > 0 {
		h += p.s(6)
	}
	p.warningText = ""
	if p.spec.warning != "" {
		warnChars := popup.CharBudget(float64(innerW-p.s(28)), 14, p.scale, 0.58)
		wlines := popup.CapLines(popup.Wrap("!  "+p.spec.warning, warnChars), 2)
		p.warningText = strings.Join(wlines, "\n")
		h += p.warningHeight() + p.s(16)
	}
	h += p.s(50) + pad
	cardH := h
	if cardH > sh-p.s(48) {
		cardH = sh - p.s(48)
	}
	p.winW = cardW + 2*p.margin
	p.winH = cardH + 2*p.margin
	p.winX = (sw - p.winW) / 2
	p.winY = (sh - p.winH) / 2
	denyLabel := p.spec.denyLabel
	if denyLabel == "" {
		denyLabel = "Deny"
	}
	approveLabel := p.spec.approveLabel
	if approveLabel == "" {
		approveLabel = "Approve"
	}
	x0 := p.margin + pad
	btnY := p.margin + cardH - pad - p.s(50)
	btnW := (innerW - p.s(12)) / 2
	p.buttons = []promptButton{
		{choice: "deny_once", label: denyLabel, enabled: true, r: rect{int32(x0), int32(btnY), int32(x0 + btnW), int32(btnY + p.s(50))}},
		{choice: "approve_once", label: approveLabel, approve: true, enabled: true, r: rect{int32(x0 + btnW + p.s(12)), int32(btnY), int32(x0 + innerW), int32(btnY + p.s(50))}},
	}
}
func (p *promptState) metaHeight(lines []string) int {
	if len(lines) > 1 {
		return p.s(24) + (len(lines)-1)*p.s(20)
	}
	return p.s(26)
}

func (p *promptState) warningHeight() int {
	lines := strings.Count(p.warningText, "\n") + 1
	if lines > 1 {
		return p.s(42) + (lines-1)*p.s(20)
	}
	return p.s(42)
}

// buttonAt returns the enabled button index at (x,y), or -1.
func (p *promptState) menuItems() []promptButton {
	if p.dropdown < 0 {
		return nil
	}
	rem := p.spec.rememberable
	var items []promptButton
	if p.dropdown == 1 {
		items = []promptButton{
			{choice: "approve_once", label: "Approve once", approve: true, enabled: true, small: true},
			{choice: "approve_session", label: "Approve for this session", approve: true, enabled: rem, small: true},
			{choice: "approve_always", label: "Always allow this exact thing", approve: true, enabled: rem, small: true},
			{choice: "approve_limited_1h", label: "Approve for 1 hour", approve: true, enabled: rem, small: true},
			{choice: "approve_limited_uses", label: "Approve next 5 uses", approve: true, enabled: rem, small: true},
		}
	} else {
		items = []promptButton{
			{choice: "deny_once", label: "Deny once", enabled: true, small: true},
			{choice: "deny_always", label: "Deny always this exact thing", enabled: rem, small: true},
			{choice: "deny_pause", label: "Deny + pause Muse", enabled: true, small: true},
			{choice: "ask_later", label: "Ask me later", enabled: true, small: true},
		}
	}
	base := p.buttons[p.dropdown]
	w := p.s(324)
	x0 := int(base.r.left)
	if p.dropdown == 1 {
		x0 = int(base.r.right) - w
	}
	y := int(base.r.top) - p.s(8) - len(items)*p.s(42)
	for i := range items {
		items[i].r = rect{int32(x0), int32(y + i*p.s(42)), int32(x0 + w), int32(y + (i+1)*p.s(42))}
	}
	return items
}
func (p *promptState) buttonAt(x, y int) int {
	for i, b := range p.menuItems() {
		if b.enabled && inRect(b.r, x, y) {
			return 100 + i
		}
	}
	for i, b := range p.buttons {
		if b.enabled && inRect(b.r, x, y) {
			return i
		}
	}
	return -1
}

func showPromptCustom(spec promptSpec) (choice string, decided bool) {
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
		return "", false
	}

	p := &promptState{spec: spec, hover: -1, pressed: -1, focus: 0, scale: 1, dropdown: -1}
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
		return "", false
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
		return "deny_once", true
	}
	return p.result, true
}

// decideChoice records a card choice. Every approve choice is
// guard-disabled for the first 800ms; deny choices always work.
func (p *promptState) decideChoice(choice string) {
	if p.decided {
		return
	}
	if strings.HasPrefix(choice, "approve") &&
		!popup.ApproveEnabled(p.start, time.Now()) {
		return // anti-click-through guard still running
	}
	p.decided = true
	p.result = choice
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
			p.decideChoice("deny_once") // auto-deny, identical to MessageBox timeout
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
		p.decideChoice("deny_once")
		return 0
	case wmSetCursor:
		var pt point
		procGetCursorPos.Call(uintptr(unsafe.Pointer(&pt)))
		x, y := int(pt.x)-p.winX, int(pt.y)-p.winY
		if p.buttonAt(x, y) >= 0 {
			hand, _, _ := procLoadCursorW.Call(0, idcHand)
			procSetCursor.Call(hand)
			return 1
		}
	case wmMouseMove:
		x := int(int16(lParam & 0xffff))
		y := int(int16((lParam >> 16) & 0xffff))
		hover := p.buttonAt(x, y)
		if hover != p.hover {
			p.hover = hover
			p.render()
		}
		return 0
	case wmLButtonDown:
		x := int(int16(lParam & 0xffff))
		y := int(int16((lParam >> 16) & 0xffff))
		if idx := p.buttonAt(x, y); idx >= 0 {
			p.pressed, p.focus = idx, idx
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
		if pressed >= 100 {
			items := p.menuItems()
			if pressed-100 < len(items) && inRect(items[pressed-100].r, x, y) {
				p.decideChoice(items[pressed-100].choice)
			}
			p.render()
		} else if pressed >= 0 && pressed < len(p.buttons) &&
			inRect(p.buttons[pressed].r, x, y) {
			// Arrow zone (right 44px) toggles dropdown; main area = once.
			if p.spec.flexible && x > int(p.buttons[pressed].r.right)-p.s(44) {
				if p.dropdown == pressed {
					p.dropdown = -1
				} else {
					p.dropdown = pressed
				}
				p.render()
				return 0
			}
			p.decideChoice(p.buttons[pressed].choice) // guard inside
			if !p.decided {
				p.render() // guard still running: stay open
			}
		} else {
			p.render()
		}
		return 0
	case wmKeyDown:
		switch wParam {
		case vkEscape:
			p.decideChoice("deny_once") // Esc always = deny once
		case vkTab:
			// Cycle enabled buttons only, starting from Deny once.
			for i := 1; i <= len(p.buttons); i++ {
				next := (p.focus + i) % len(p.buttons)
				if p.buttons[next].enabled {
					p.focus = next
					break
				}
			}
			p.render()
		case vkSpace:
			if p.focus >= 0 && p.focus < len(p.buttons) &&
				p.buttons[p.focus].enabled {
				p.decideChoice(p.buttons[p.focus].choice)
				if !p.decided {
					p.render()
				}
			}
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
	pad := p.s(28)
	innerW := cardW - 2*pad
	for i := 12; i >= 1; i-- {
		c.roundedRect(m-i, m-i+p.s(8), m+cardW+i, m+cardH+i+p.s(8), p.s(20)+i, 0, 0, 0, uint8(12))
	}
	c.roundedRect(m, m, m+cardW, m+cardH, p.s(20), colCard.r, colCard.g, colCard.b, 255)
	border := rgb{36, 91, 134}
	for x := m + p.s(20); x < m+cardW-p.s(20); x++ {
		c.setPx(x, m, border.r, border.g, border.b, 255)
		c.setPx(x, m+cardH-1, border.r, border.g, border.b, 255)
	}
	for y := m + p.s(20); y < m+cardH-p.s(20); y++ {
		c.setPx(m, y, border.r, border.g, border.b, 255)
		c.setPx(m+cardW-1, y, border.r, border.g, border.b, 255)
	}
	// Slim countdown progress, inset from rounded corners.
	frac := popup.RemainingFraction(p.start, p.deadline, now)
	barCol := acc
	if time.Until(p.deadline) < 10*time.Second {
		barCol = colRed
	}
	c.roundedRect(m+pad, m+p.s(8), m+cardW-pad, m+p.s(11), p.s(2), 23, 50, 77, 255)
	if frac > 0 {
		c.roundedRect(m+pad, m+p.s(8), m+pad+int(float64(innerW)*frac), m+p.s(11), p.s(2), barCol.r, barCol.g, barCol.b, 255)
	}
	x := m + pad
	y := m + pad
	// Icon tile (not emoji-dependent circle): tinted rounded square + glyph.
	ic := tint(acc, 0.20)
	c.roundedRect(x, y, x+p.s(48), y+p.s(48), p.s(14), ic.r, ic.g, ic.b, 255)
	glyph := p.spec.glyph
	if glyph == "🛡" {
		glyph = "!"
	}
	if glyph == "🖥" {
		glyph = "▣"
	}
	if glyph == "📋" {
		glyph = "≡"
	}
	if glyph == "🔗" {
		glyph = "↗"
	}
	c.textEx(glyph, x, y+p.s(2), p.s(48), p.s(44), p.s(24), 600, "Segoe UI", lighten(acc, 0.25).r, lighten(acc, 0.25).g, lighten(acc, 0.25).b, dtSingleLine|dtVCenter|dtCenter|dtNoPrefix)
	// Countdown pill.
	cd := popup.CountdownText(p.deadline, now)
	pillW := p.s(64)
	pillX := m + cardW - pad - pillW
	c.roundedRect(pillX, y+p.s(4), pillX+pillW, y+p.s(34), p.s(15), 16, 42, 68, 255)
	c.textEx(cd, pillX, y+p.s(4), pillW, p.s(30), p.s(14), 600, "Segoe UI", colMuted.r, colMuted.g, colMuted.b, dtSingleLine|dtVCenter|dtCenter|dtNoPrefix)
	titleX := x + p.s(64)
	titleW := pillX - titleX - p.s(12)
	c.textEx(p.spec.title, titleX, y-p.s(2), titleW, p.s(30), p.s(20), 600, "Segoe UI", 242, 248, 255, dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
	if p.spec.subtitle != "" && p.spec.subtitle != p.spec.title {
		c.textEx(p.spec.subtitle, titleX, y+p.s(26), titleW, p.s(22), p.s(14), 400, "Segoe UI", colMuted.r, colMuted.g, colMuted.b, dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
	}
	y += p.s(48) + p.s(20)
	if p.bodyText != "" {
		lines := strings.Count(p.bodyText, "\n") + 1
		c.textEx(p.bodyText, x, y, innerW, lines*p.s(22), p.s(15), 400, "Segoe UI", 226, 238, 250, dtWordBreak|dtNoPrefix)
		y += lines*p.s(22) + p.s(14)
	}
	if p.spec.code != "" {
		lines := strings.Count(p.codeText, "\n") + 1
		blockH := lines*p.s(20) + p.s(32)
		c.roundedRect(x, y, x+innerW, y+blockH, p.s(14), colCode.r, colCode.g, colCode.b, 255)
		c.roundedRect(x, y+p.s(12), x+p.s(3), y+blockH-p.s(12), p.s(2), acc.r, acc.g, acc.b, 255)
		c.textEx(p.codeText, x+p.s(16), y+p.s(16), innerW-p.s(32), lines*p.s(20), p.s(13), 400, "Consolas", 214, 234, 252, dtWordBreak|dtNoPrefix)
		y += blockH + p.s(14)
	}
	for i, row := range p.spec.meta {
		lines := p.metaLines[i]
		h := p.metaHeight(lines)
		c.textEx(strings.ToUpper(row.label), x, y, p.s(132), p.s(24), p.s(11), 600, "Segoe UI", colFaint.r, colFaint.g, colFaint.b, dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
		c.textEx(strings.Join(lines, "\n"), x+p.s(140), y+p.s(2), innerW-p.s(140), h, p.s(13), 400, "Consolas", 220, 238, 252, dtWordBreak|dtNoPrefix)
		y += h
	}
	if len(p.spec.meta) > 0 {
		y += p.s(6)
	}
	if p.spec.warning != "" {
		wc := tint(acc, 0.16)
		wh := p.warningHeight()
		c.roundedRect(x, y, x+innerW, y+wh, p.s(12), wc.r, wc.g, wc.b, 255)
		c.textEx(p.warningText, x+p.s(14), y+p.s(11), innerW-p.s(28), wh-p.s(22), p.s(14), 600, "Segoe UI", lighten(acc, 0.42).r, lighten(acc, 0.42).g, lighten(acc, 0.42).b, dtWordBreak|dtNoPrefix)
	}
	for i, b := range p.buttons {
		p.renderButton(c, i, b, now)
	}
	if p.spec.flexible && p.dropdown >= 0 {
		items := p.menuItems()
		if len(items) > 0 {
			x0, y0 := int(items[0].r.left), int(items[0].r.top)
			x1, y1 := int(items[len(items)-1].r.right), int(items[len(items)-1].r.bottom)
			for i := 8; i >= 1; i-- {
				c.roundedRect(x0-i, y0-i+p.s(4), x1+i, y1+i+p.s(4), p.s(14)+i, 0, 0, 0, uint8(16))
			}
			c.roundedRect(x0, y0, x1, y1, p.s(14), 13, 39, 66, 255)
			for i, b := range items {
				p.renderButton(c, 100+i, b, now)
			}
		}
	}
	prog := math.Min(1, float64(now.Sub(p.start))/float64(150*time.Millisecond))
	fade := 0.15 + 0.85*prog
	slide := int(float64(p.s(10)) * (1 - prog))
	c.present(p.hwnd, p.winX, p.winY+slide, fade)
}
func (p *promptState) renderButton(c *canvas, idx int, b promptButton, now time.Time) {
	x0, y0, x1, y1 := int(b.r.left), int(b.r.top), int(b.r.right), int(b.r.bottom)
	hover := p.hover == idx && b.enabled
	pressed := p.pressed == idx && b.enabled
	acc := p.spec.accent
	if b.small {
		font := p.s(14)
		bg := rgb{16, 42, 68}
		if hover {
			bg = rgb{23, 58, 92}
		}
		if pressed {
			bg = rgb{11, 33, 56}
		}
		c.roundedRect(x0+p.s(6), y0+p.s(3), x1-p.s(6), y1-p.s(3), p.s(10), bg.r, bg.g, bg.b, 255)
		tc := rgb{242, 248, 255}
		if !b.enabled {
			tc = rgb{125, 155, 184}
		}
		c.textEx(b.label, x0+p.s(18), y0, x1-x0-p.s(36), y1-y0, font, 500, "Segoe UI", tc.r, tc.g, tc.b, dtSingleLine|dtVCenter|dtNoPrefix|dtEllipsis)
		return
	}
	font := p.s(15)
	if len([]rune(b.label)) > 16 {
		font = p.s(13)
	}
	radius := p.s(14)
	guard := popup.GuardFraction(p.start, now)
	if b.approve {
		bg := acc
		if hover {
			bg = lighten(bg, 0.10)
		}
		if pressed {
			bg = tint(bg, 0.86)
		}
		if guard < 1 {
			bg = tint(bg, 0.42)
		}
		c.roundedRect(x0, y0, x1, y1, radius, bg.r, bg.g, bg.b, 255)
		if guard < 1 {
			fw := int(float64(x1-x0) * guard)
			c.roundedRect(x0+p.s(10), y1-p.s(6), x0+p.s(10)+fw-p.s(20), y1-p.s(3), p.s(2), 255, 255, 255, 210)
		}
	} else {
		bg := rgb{16, 42, 68}
		if hover {
			bg = rgb{23, 58, 92}
		}
		if pressed {
			bg = rgb{11, 33, 56}
		}
		c.roundedRect(x0, y0, x1, y1, radius, bg.r, bg.g, bg.b, 255)
	}
	tc := rgb{242, 248, 255}
	if b.approve && int(acc.r)+int(acc.g)+int(acc.b) > 420 {
		tc = rgb{5, 13, 24} // dark text on bright cyan fill
	}
	if b.approve && guard < 1 {
		tc = rgb{190, 220, 244}
	}
	labelW := x1 - x0
	if p.spec.flexible {
		labelW -= p.s(44)
	}
	c.textEx(b.label, x0, y0, labelW, y1-y0, font, 600, "Segoe UI", tc.r, tc.g, tc.b, dtSingleLine|dtVCenter|dtCenter|dtNoPrefix|dtEllipsis)
	if p.spec.flexible {
		div := x1 - p.s(44)
		for yy := y0 + p.s(12); yy < y1-p.s(12); yy++ {
			c.setPx(div, yy, 255, 255, 255, 70)
		}
		c.textEx("▾", div, y0, p.s(44), y1-y0, p.s(15), 600, "Segoe UI", tc.r, tc.g, tc.b, dtSingleLine|dtVCenter|dtCenter|dtNoPrefix)
	}
	if p.focus == idx {
		fc := rgb{34, 211, 238}
		for x := x0 - p.s(3); x < x1+p.s(3); x++ {
			c.setPx(x, y0-p.s(3), fc.r, fc.g, fc.b, 255)
			c.setPx(x, y1+p.s(2), fc.r, fc.g, fc.b, 255)
		}
		for y := y0 - p.s(3); y < y1+p.s(3); y++ {
			c.setPx(x0-p.s(3), y, fc.r, fc.g, fc.b, 255)
			c.setPx(x1+p.s(2), y, fc.r, fc.g, fc.b, 255)
		}
	}
}
