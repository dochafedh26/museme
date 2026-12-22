//go:build windows

package main

// Modern dark wizard matching the tray consent card (colCard background,
// blue accent, Segoe UI, rounded buttons). Pure Win32 custom painting,
// stdlib only. Pages:
//
//	install:   Welcome -> Checks -> Shared folder -> Installing -> Done
//	           (Done shows a copy-paste prompt for Muse: install
//	           skill/client, check Tailscale, then pair from tray)
//	uninstall: Confirm -> Removing -> Done
//	any failure lands on an Error page with the log path and Retry.

import (
	"context"
	"errors"
	"fmt"
	"runtime"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"
	"unsafe"

	"museme/internal/tailscale"
)

var (
	procRegisterClassExW   = user32.NewProc("RegisterClassExW")
	procCreateWindowExW    = user32.NewProc("CreateWindowExW")
	procDefWindowProcW     = user32.NewProc("DefWindowProcW")
	procShowWindow         = user32.NewProc("ShowWindow")
	procUpdateWindow       = user32.NewProc("UpdateWindow")
	procGetMessageW        = user32.NewProc("GetMessageW")
	procTranslateMessage   = user32.NewProc("TranslateMessage")
	procDispatchMessageW   = user32.NewProc("DispatchMessageW")
	procPostMessageW       = user32.NewProc("PostMessageW")
	procPostQuitMessage    = user32.NewProc("PostQuitMessage")
	procBeginPaint         = user32.NewProc("BeginPaint")
	procEndPaint           = user32.NewProc("EndPaint")
	procInvalidateRect     = user32.NewProc("InvalidateRect")
	procLoadCursorW        = user32.NewProc("LoadCursorW")
	procLoadIconW          = user32.NewProc("LoadIconW")
	procDrawIconEx         = user32.NewProc("DrawIconEx")
	procSetCursor          = user32.NewProc("SetCursor")
	procGetClientRect      = user32.NewProc("GetClientRect")
	procGetWindowTextW     = user32.NewProc("GetWindowTextW")
	procSetWindowTextW     = user32.NewProc("SetWindowTextW")
	procSetWindowPos       = user32.NewProc("SetWindowPos")
	procGetSystemMetrics   = user32.NewProc("GetSystemMetrics")
	procSetFocus           = user32.NewProc("SetFocus")
	procDestroyWindow      = user32.NewProc("DestroyWindow")
	procMessageBoxW        = user32.NewProc("MessageBoxW")
	procGetModuleHandleW   = kernel32.NewProc("GetModuleHandleW")
	procGetDpiForWindow    = user32.NewProc("GetDpiForWindow")
	procSetProcessDPIAware = user32.NewProc("SetProcessDPIAware")
	procSendMessageW       = user32.NewProc("SendMessageW")

	procCreateSolidBrush   = gdi32.NewProc("CreateSolidBrush")
	procCreatePen          = gdi32.NewProc("CreatePen")
	procCreateFontW        = gdi32.NewProc("CreateFontW")
	procSelectObject       = gdi32.NewProc("SelectObject")
	procDeleteObject       = gdi32.NewProc("DeleteObject")
	procSetTextColor       = gdi32.NewProc("SetTextColor")
	procSetBkMode          = gdi32.NewProc("SetBkMode")
	procSetBkColor         = gdi32.NewProc("SetBkColor")
	procDrawTextW          = user32.NewProc("DrawTextW")
	procFillRect           = user32.NewProc("FillRect")
	procRoundRect          = gdi32.NewProc("RoundRect")
	procEllipse            = gdi32.NewProc("Ellipse")
	procCreateCompatibleDC = gdi32.NewProc("CreateCompatibleDC")
	procCreateCompatibleBM = gdi32.NewProc("CreateCompatibleBitmap")
	procBitBlt             = gdi32.NewProc("BitBlt")
	procDeleteDC           = gdi32.NewProc("DeleteDC")

	procOpenClipboard    = user32.NewProc("OpenClipboard")
	procEmptyClipboard   = user32.NewProc("EmptyClipboard")
	procSetClipboardData = user32.NewProc("SetClipboardData")
	procCloseClipboard   = user32.NewProc("CloseClipboard")
	procGlobalAlloc      = kernel32.NewProc("GlobalAlloc")
	procGlobalLock       = kernel32.NewProc("GlobalLock")
	procGlobalUnlock     = kernel32.NewProc("GlobalUnlock")
	procGlobalFree       = kernel32.NewProc("GlobalFree")
	procRtlMoveMemory    = kernel32.NewProc("RtlMoveMemory")

	procSHBrowseForFolderW   = shell32.NewProc("SHBrowseForFolderW")
	procSHGetPathFromIDListW = shell32.NewProc("SHGetPathFromIDListW")
	procCoTaskMemFree        = ole32.NewProc("CoTaskMemFree")
)

const (
	wmDestroy      = 0x0002
	wmPaint        = 0x000F
	wmClose        = 0x0010
	wmKeyDown      = 0x0100
	wmMouseMove    = 0x0200
	wmLButtonDown  = 0x0201
	wmLButtonUp    = 0x0202
	wmNCHitTest    = 0x0084
	wmSetCursor    = 0x0020
	wmCtlColorEdit = 0x0133
	wmAppProgress  = 0x8001
	wmAppChecks    = 0x8002
	wmAppDone      = 0x8003
	htCaption      = 2
	wsPopup        = 0x80000000
	wsVisible      = 0x10000000
	wsChild        = 0x40000000
	wsBorder       = 0x00800000
	wsExAppWindow  = 0x00040000
	esAutoHScroll  = 0x0080
	esMultiline    = 0x0004
	esAutoVScroll  = 0x0040
	esReadOnly     = 0x0800
	wsTabStop      = 0x00010000
	wsVScroll      = 0x00200000
	emSetSel       = 0x00B1
	emSetMargins   = 0x00D3
	cfUnicodeText  = 13
	gmemMoveable   = 0x0002
	swShow         = 5
	swHide         = 0
	dtLeft         = 0x0000
	dtCenter       = 0x0001
	dtVCenter      = 0x0004
	dtWordBreak    = 0x0010
	dtNoPrefix     = 0x0800
	dtSingleLine   = 0x0020
	dtEndEllipsis  = 0x8000
	transparentBk  = 1
	idcArrow       = 32512
	idcHand        = 32649
	vkEscape       = 0x1B
	vkReturn       = 0x0D
	smCXScreen     = 0
	smCYScreen     = 1
	wmSetFont      = 0x0030
)

type rect struct{ left, top, right, bottom int32 }

func (r rect) contains(x, y int) bool {
	return int32(x) >= r.left && int32(x) < r.right && int32(y) >= r.top && int32(y) < r.bottom
}
func (r rect) w() int { return int(r.right - r.left) }
func (r rect) h() int { return int(r.bottom - r.top) }

type rgb struct{ r, g, b byte }

func (c rgb) colorRef() uintptr {
	return uintptr(uint32(c.r) | uint32(c.g)<<8 | uint32(c.b)<<16)
}

var (
	colCard   = rgb{30, 30, 34}
	colPanel  = rgb{38, 38, 44}
	colCode   = rgb{18, 18, 21}
	colAccent = rgb{10, 132, 255}
	colText   = rgb{240, 240, 245}
	colMuted  = rgb{168, 168, 180}
	colFaint  = rgb{120, 120, 132}
	colGreen  = rgb{48, 209, 88}
	colRed    = rgb{255, 69, 58}
	colAmber  = rgb{255, 159, 10}
	colBorder = rgb{58, 58, 66}
)

type page int

const (
	pageWelcome page = iota
	pageChecks
	pageFolder
	pageInstalling
	pageDone
	pageError
	pageUninstallConfirm
	pageUninstalling
	pageUninstalled
)

type stepState struct {
	state  string // "" pending, run, ok, warn, fail
	detail string
}

type button struct {
	id      string
	label   string
	r       rect
	enabled bool
	primary bool
	danger  bool
}

type wizard struct {
	opts  Options
	paths Paths
	hwnd  uintptr
	edit  uintptr // shared-folder path (folder page)
	// Done-page onboarding prompt: selectable read-only text plus a
	// Copy button (Win32 clipboard), so the user can paste the
	// prompt into their Muse even if the clipboard is busy.
	promptEdit uintptr
	promptText string // text currently in promptEdit (avoid resets)
	copyState  string // "" | copied | failed
	scale      float64
	winW       int
	winH       int
	page       page
	hover      string
	pressed    string

	checks     []Check
	checksBusy bool
	tailnetIP  string

	// Tailscale onboarding (Checks page; see tailscale_windows.go).
	tsBusy         bool
	tsCancel       context.CancelFunc
	tsStatus       string
	tsStatusKind   string  // info|ok|warn|error
	tsProgress     float64 // 0..1, -1 = indeterminate/no bar
	tsAutoAdvance  bool    // onboarding succeeded: advance once checks pass
	tsForceInstall bool    // previous attempt timed out: reinstall on retry
	tsLog          *tsLogger
	folderError    string
	steps          []stepState
	stepNames      []string
	cancel         atomic.Bool
	working        bool
	installRes     *InstallResult
	uninstallRes   *UninstallResult
	errText        string

	keepData   bool
	removeUser bool

	mu    sync.Mutex
	queue []func()
	fonts map[string]uintptr
	brush map[rgb]uintptr
}

var wiz *wizard

func (w *wizard) s(v float64) int { return int(v*w.scale + 0.5) }

func runWizard(opts Options) int {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	procSetProcessDPIAware.Call()

	w := &wizard{
		opts:       opts,
		paths:      resolvePaths(opts),
		scale:      1,
		keepData:   opts.KeepData,
		removeUser: opts.RemoveUser,
		tsProgress: -1,
		fonts:      map[string]uintptr{},
		brush:      map[rgb]uintptr{},
	}
	if opts.Uninstall {
		w.page = pageUninstallConfirm
	}
	wiz = w

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
	type wndClassEx struct {
		cbSize        uint32
		style         uint32
		lpfnWndProc   uintptr
		cbClsExtra    int32
		cbWndExtra    int32
		hInstance     uintptr
		hIcon         uintptr
		hCursor       uintptr
		hbrBackground uintptr
		lpszMenuName  *uint16
		lpszClassName *uint16
		hIconSm       uintptr
	}
	brandIcon, _, _ := procLoadIconW.Call(hInstance, 1) // embedded resource 1
	wc := wndClassEx{
		cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
		lpfnWndProc:   syscall.NewCallback(wizardWndProc),
		hInstance:     hInstance,
		hIcon:         brandIcon,
		hCursor:       cursor,
		lpszClassName: wstr("MuseMESetupWindow"),
		hIconSm:       brandIcon,
	}
	if r, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc))); r == 0 {
		messageBox("Could not create the setup window.", "MuseME Setup")
		return 1
	}
	sw, _, _ := procGetSystemMetrics.Call(smCXScreen)
	sh, _, _ := procGetSystemMetrics.Call(smCYScreen)
	// 648 tall (was 580) so the Checks page fits the Tailscale
	// onboarding status panel + action row without crowding.
	w.winW, w.winH = 780, 648
	x := (int(sw) - w.winW) / 2
	y := (int(sh) - w.winH) / 2
	title := "MuseME Setup"
	if opts.Uninstall {
		title = "Uninstall MuseME"
	}
	h, _, _ := procCreateWindowExW.Call(wsExAppWindow,
		uintptr(unsafe.Pointer(wstr("MuseMESetupWindow"))),
		uintptr(unsafe.Pointer(wstr(title))),
		wsPopup|wsBorder, uintptr(x), uintptr(y), uintptr(w.winW), uintptr(w.winH),
		0, 0, hInstance, 0)
	if h == 0 {
		messageBox("Could not create the setup window.", "MuseME Setup")
		return 1
	}
	w.hwnd = h
	// DPI scale, then resize/recenter.
	if dpi, _, _ := procGetDpiForWindow.Call(h); dpi >= 72 && dpi <= 480 {
		w.scale = float64(dpi) / 96.0
	}
	w.winW, w.winH = w.s(780), w.s(648)
	x = (int(sw) - w.winW) / 2
	y = (int(sh) - w.winH) / 2
	procSetWindowPos.Call(h, 0, uintptr(x), uintptr(y), uintptr(w.winW), uintptr(w.winH), 0x0004)

	// Workspace edit control (shown only on the folder page).
	edit, _, _ := procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(wstr("EDIT"))),
		uintptr(unsafe.Pointer(wstr(w.paths.Workspace))),
		wsChild|wsBorder|esAutoHScroll,
		0, 0, 100, 30, h, 0, hInstance, 0)
	w.edit = edit
	if edit != 0 {
		procSendMessageW.Call(edit, wmSetFont, w.font(15, 400, "Segoe UI"), 1)
	}

	// Onboarding prompt edit (shown only on the Done page).
	promptEdit, _, _ := procCreateWindowExW.Call(0,
		uintptr(unsafe.Pointer(wstr("EDIT"))),
		uintptr(unsafe.Pointer(wstr(""))),
		wsChild|wsBorder|wsTabStop|wsVScroll|esMultiline|esAutoVScroll|esReadOnly,
		0, 0, 100, 100, h, 0, hInstance, 0)
	w.promptEdit = promptEdit
	if promptEdit != 0 {
		procSendMessageW.Call(promptEdit, wmSetFont, w.font(13, 400, "Segoe UI"), 1)
		// EC_LEFTMARGIN|EC_RIGHTMARGIN, margins in low/high words.
		margin := uintptr(w.s(10)) | uintptr(w.s(10))<<16
		procSendMessageW.Call(promptEdit, emSetMargins, 0x0001|0x0002, margin)
	}

	procShowWindow.Call(h, swShow)
	procUpdateWindow.Call(h)

	type msg struct {
		hwnd    uintptr
		message uint32
		wParam  uintptr
		lParam  uintptr
		time    uint32
		pt      struct{ x, y int32 }
	}
	var m msg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
	if w.page == pageDone || w.page == pageUninstalled {
		return 0
	}
	if w.errText != "" {
		return 1
	}
	return 0
}

func messageBox(text, title string) {
	procMessageBoxW.Call(0, uintptr(unsafe.Pointer(wstr(text))),
		uintptr(unsafe.Pointer(wstr(title))), 0x00000040) // MB_ICONINFORMATION
}

func (w *wizard) invalidate() {
	procInvalidateRect.Call(w.hwnd, 0, 0)
}

func (w *wizard) post(fn func(), msgID uintptr) {
	w.mu.Lock()
	w.queue = append(w.queue, fn)
	w.mu.Unlock()
	procPostMessageW.Call(w.hwnd, msgID, 0, 0)
}

func (w *wizard) drain() {
	for {
		w.mu.Lock()
		if len(w.queue) == 0 {
			w.mu.Unlock()
			return
		}
		fn := w.queue[0]
		w.queue = w.queue[1:]
		w.mu.Unlock()
		fn()
	}
}

func wizardWndProc(hwnd uintptr, msg uint32, wParam, lParam uintptr) uintptr {
	w := wiz
	if w == nil {
		r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
		return r
	}
	switch msg {
	case wmPaint:
		w.paint()
		return 0
	case wmAppProgress, wmAppChecks, wmAppDone:
		w.drain()
		w.syncEdit()
		w.invalidate()
		return 0
	case wmNCHitTest:
		// Drag by the header band.
		x := int(int16(lParam & 0xffff))
		y := int(int16((lParam >> 16) & 0xffff))
		var wr rect
		procGetWindowRect.Call(hwnd, uintptr(unsafe.Pointer(&wr)))
		if y-int(wr.top) < w.s(64) && x-int(wr.left) < w.winW-w.s(56) {
			return htCaption
		}
	case wmMouseMove:
		x, y := mouseXY(lParam)
		id := w.hitButton(x, y)
		if id != w.hover {
			w.hover = id
			w.invalidate()
		}
	case wmSetCursor:
		if w.hover != "" {
			cur, _, _ := procLoadCursorW.Call(0, idcHand)
			procSetCursor.Call(cur)
			return 1
		}
	case wmLButtonDown:
		x, y := mouseXY(lParam)
		w.pressed = w.hitButton(x, y)
		w.invalidate()
	case wmLButtonUp:
		x, y := mouseXY(lParam)
		id := w.hitButton(x, y)
		pressed := w.pressed
		w.pressed = ""
		if id != "" && id == pressed {
			w.onButton(id)
		}
		w.syncEdit()
		w.invalidate()
	case wmKeyDown:
		if wParam == vkEscape {
			w.onEscape()
		} else if wParam == vkReturn {
			w.onEnter()
		}
	case wmCtlColorEdit:
		procSetTextColor.Call(wParam, colText.colorRef())
		procSetBkColor.Call(wParam, colCode.colorRef())
		return w.brushFor(colCode)
	case wmClose:
		if w.tsBusy {
			w.cancelTailscale()
			return 0
		}
		if w.working {
			w.cancel.Store(true)
			return 0
		}
		procDestroyWindow.Call(hwnd)
		return 0
	case wmDestroy:
		procPostQuitMessage.Call(0)
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, uintptr(msg), wParam, lParam)
	return r
}

var procGetWindowRect = user32.NewProc("GetWindowRect")

func mouseXY(lParam uintptr) (int, int) {
	return int(int16(lParam & 0xffff)), int(int16((lParam >> 16) & 0xffff))
}

// syncEdit positions/shows the child EDIT controls for the current
// page: the shared-folder path on the folder page, the selectable
// onboarding prompt on the Done page, neither elsewhere.
func (w *wizard) syncEdit() {
	if w.edit != 0 {
		if w.page == pageFolder {
			x, y, width, height := w.s(48), w.s(252), w.winW-w.s(96)-w.s(132), w.s(40)
			procSetWindowPos.Call(w.edit, 0, uintptr(x), uintptr(y), uintptr(width), uintptr(height), 0x0004|0x0040)
			procShowWindow.Call(w.edit, swShow)
		} else {
			procShowWindow.Call(w.edit, swHide)
		}
	}
	if w.promptEdit != 0 {
		if w.page == pageDone {
			// Multiline EDIT wants CRLF line breaks.
			text := strings.ReplaceAll(w.donePrompt(), "\n", "\r\n")
			if text != w.promptText {
				w.promptText = text
				procSetWindowTextW.Call(w.promptEdit, uintptr(unsafe.Pointer(wstr(text))))
			}
			r := w.promptRect()
			procSetWindowPos.Call(w.promptEdit, 0, uintptr(r.left), uintptr(r.top),
				uintptr(r.w()), uintptr(r.h()), 0x0004|0x0040)
			procShowWindow.Call(w.promptEdit, swShow)
		} else {
			procShowWindow.Call(w.promptEdit, swHide)
		}
	}
}

// donePrompt is the onboarding prompt for the finished install.
func (w *wizard) donePrompt() string {
	if w.installRes != nil {
		return MuseOnboardingPrompt(w.installRes.Workspace, w.installRes.Paired)
	}
	return MuseOnboardingPrompt(w.paths.Workspace, false)
}

// promptRect is the Done-page prompt box. It shrinks a little when
// install warnings need a line in the details box below it.
func (w *wizard) promptRect() rect {
	bottom := w.s(448)
	if w.installRes != nil && len(w.installRes.Warnings) > 0 {
		bottom = w.s(424)
	}
	return rect{int32(w.s(48)), int32(w.s(232)), int32(w.winW - w.s(48)), int32(bottom)}
}

// copyPromptToClipboard puts text on the Windows clipboard as
// CF_UNICODETEXT (same proven route as the tray pairing card).
// Returns false if the clipboard stayed busy; the caller then
// selects the prompt text so Ctrl+C still works.
func (w *wizard) copyPromptToClipboard(text string) bool {
	encoded, err := syscall.UTF16FromString(text)
	if err != nil || len(encoded) == 0 {
		return false
	}
	size := uintptr(len(encoded) * 2)
	mem, _, _ := procGlobalAlloc.Call(gmemMoveable, size)
	if mem == 0 {
		return false
	}
	ptr, _, _ := procGlobalLock.Call(mem)
	if ptr == 0 {
		procGlobalFree.Call(mem)
		return false
	}
	procRtlMoveMemory.Call(ptr, uintptr(unsafe.Pointer(&encoded[0])), size)
	procGlobalUnlock.Call(mem)
	opened := false
	for attempt := 0; attempt < 10; attempt++ {
		if r, _, _ := procOpenClipboard.Call(w.hwnd); r != 0 {
			opened = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !opened {
		procGlobalFree.Call(mem)
		return false
	}
	defer procCloseClipboard.Call()
	if r, _, _ := procEmptyClipboard.Call(); r == 0 {
		procGlobalFree.Call(mem)
		return false
	}
	if r, _, _ := procSetClipboardData.Call(cfUnicodeText, mem); r == 0 {
		procGlobalFree.Call(mem)
		return false
	}
	// Ownership of mem passed to the clipboard; do not free.
	return true
}

func (w *wizard) editText() string {
	if w.edit == 0 {
		return w.paths.Workspace
	}
	buf := make([]uint16, 1024)
	n, _, _ := procGetWindowTextW.Call(w.edit, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)))
	return syscall.UTF16ToString(buf[:n])
}

// --- buttons / layout ----------------------------------------------------------

func (w *wizard) buttons() []button {
	by := w.winH - w.s(76)
	bh := w.s(44)
	mk := func(id, label string, x, width int, primary, danger, enabled bool) button {
		return button{id: id, label: label, primary: primary, danger: danger, enabled: enabled,
			r: rect{int32(x), int32(by), int32(x + width), int32(by + bh)}}
	}
	mkRow := func(id, label string, x, y, width int, primary, enabled bool) button {
		return button{id: id, label: label, primary: primary, enabled: enabled,
			r: rect{int32(x), int32(y), int32(x + width), int32(y + bh)}}
	}
	right := w.winW - w.s(48)
	primaryW, secondaryW := w.s(168), w.s(120)
	closeBtn := button{id: "close", label: "✕", enabled: true,
		r: rect{int32(w.winW - w.s(52)), int32(w.s(12)), int32(w.winW - w.s(12)), int32(w.s(52))}}

	switch w.page {
	case pageWelcome:
		return []button{closeBtn,
			mk("cancel", "Cancel", right-primaryW-secondaryW-w.s(12), secondaryW, false, false, true),
			mk("next", "Get started", right-primaryW, primaryW, true, false, true)}
	case pageChecks:
		blocked := w.checksBusy || w.tsBusy || checksBlocking(w.checks) != ""
		if w.showTailscaleActions() {
			// Tailscale missing/not signed in: onboarding action row
			// above the footer. When Tailscale is already OK this
			// branch is never taken and the page is unchanged.
			ay := w.winH - w.s(132)
			idle := !w.tsBusy && !w.checksBusy
			btns := []button{closeBtn,
				mkRow("tailscale-install", "Install Tailscale for me", w.s(48), ay, w.s(232), true, idle),
				mkRow("recheck", "I already installed it - recheck", w.s(292), ay, w.s(272), false, idle),
				mkRow("tailscale-dl", "Get Tailscale ↗", w.s(576), ay, w.s(156), false, true),
				mk("back", "Back", w.s(48), secondaryW, false, false, !w.tsBusy)}
			if w.tsBusy {
				btns = append(btns, mk("ts-cancel", "Cancel", right-primaryW, primaryW, false, false, true))
			} else {
				btns = append(btns, mk("next", "Continue", right-primaryW, primaryW, true, false, !blocked))
			}
			return btns
		}
		return []button{closeBtn,
			mk("back", "Back", w.s(48), secondaryW, false, false, true),
			mk("recheck", "Re-check", right-primaryW-secondaryW-w.s(12), secondaryW, false, false, !w.checksBusy),
			mk("next", "Continue", right-primaryW, primaryW, true, false, !blocked)}
	case pageFolder:
		return []button{closeBtn,
			mk("back", "Back", w.s(48), secondaryW, false, false, true),
			button{id: "browse", label: "Browse…", enabled: true,
				r: rect{int32(w.winW - w.s(48) - w.s(120)), int32(w.s(252)), int32(w.winW - w.s(48)), int32(w.s(292))}},
			mk("install", "Install", right-primaryW, primaryW, true, false, true)}
	case pageInstalling, pageUninstalling:
		label := "Cancel"
		if w.cancel.Load() {
			label = "Cancelling…"
		}
		return []button{mk("cancel-work", label, right-secondaryW, secondaryW, false, false, !w.cancel.Load())}
	case pageDone:
		paired := w.installRes != nil && w.installRes.Paired
		copied := w.copyState == "copied"
		// Copy is the main next action until it succeeds; then
		// Finish takes over as primary (Enter follows suit).
		return []button{closeBtn,
			mk("copy-prompt", CopyPromptButtonLabel(paired, w.copyState),
				w.s(48), w.s(300), !copied, false, true),
			mk("finish", "Finish", right-primaryW, primaryW, copied, false, true)}
	case pageUninstalled:
		return []button{closeBtn, mk("finish", "Finish", right-primaryW, primaryW, true, false, true)}
	case pageError:
		return []button{closeBtn,
			mk("close", "Close", right-primaryW-secondaryW-w.s(12), secondaryW, false, false, true),
			mk("retry", "Try again", right-primaryW, primaryW, true, false, true)}
	case pageUninstallConfirm:
		return []button{closeBtn,
			mk("cancel", "Cancel", right-primaryW-secondaryW-w.s(12), secondaryW, false, false, true),
			mk("uninstall", "Uninstall", right-primaryW, primaryW, false, true, true)}
	}
	return []button{closeBtn}
}

// tailscaleNeedsSetup reports whether Tailscale is missing or not
// signed in/connected, per the latest checks.
func (w *wizard) tailscaleNeedsSetup() bool {
	for _, c := range w.checks {
		if strings.HasPrefix(c.Name, "Tailscale") && !c.OK {
			return true
		}
	}
	return false
}

// showTailscaleActions gates the onboarding action row/status panel:
// only once checks have actually run and found Tailscale wanting
// (or while onboarding is in flight). With Tailscale already OK the
// Checks page keeps its original buttons and flow.
func (w *wizard) showTailscaleActions() bool {
	return w.tsBusy || (len(w.checks) > 0 && w.tailscaleNeedsSetup())
}

func (w *wizard) checkboxRects() (keep, remove rect) {
	keep = rect{int32(w.s(48)), int32(w.s(300)), int32(w.winW - w.s(48)), int32(w.s(340))}
	remove = rect{int32(w.s(48)), int32(w.s(348)), int32(w.winW - w.s(48)), int32(w.s(388))}
	return
}

func (w *wizard) hitButton(x, y int) string {
	for _, b := range w.buttons() {
		if b.enabled && b.r.contains(x, y) {
			return b.id
		}
	}
	if w.page == pageUninstallConfirm {
		keep, remove := w.checkboxRects()
		if keep.contains(x, y) {
			return "chk-keep"
		}
		if remove.contains(x, y) {
			return "chk-remove"
		}
	}
	return ""
}

func (w *wizard) onEscape() {
	if w.tsBusy {
		w.cancelTailscale()
		w.invalidate()
		return
	}
	if w.working {
		w.cancel.Store(true)
		w.invalidate()
		return
	}
	procDestroyWindow.Call(w.hwnd)
}

func (w *wizard) onEnter() {
	// Enter = primary action, except while working. Downloading and
	// running the Tailscale installer always takes an explicit
	// click, never a stray Enter.
	for _, b := range w.buttons() {
		if (b.primary || b.danger) && b.enabled && b.id != "tailscale-install" {
			w.onButton(b.id)
			w.syncEdit()
			w.invalidate()
			return
		}
	}
}

func (w *wizard) onButton(id string) {
	switch id {
	case "close", "cancel", "finish":
		if w.tsBusy {
			// First close cancels onboarding; a second one closes.
			w.cancelTailscale()
			return
		}
		procDestroyWindow.Call(w.hwnd)
	case "copy-prompt":
		if w.copyPromptToClipboard(w.donePrompt()) {
			w.copyState = "copied"
		} else {
			w.copyState = "failed"
			// Fallback: select the prompt so Ctrl+C copies it.
			if w.promptEdit != 0 {
				procSetFocus.Call(w.promptEdit)
				procSendMessageW.Call(w.promptEdit, emSetSel, 0, ^uintptr(0))
			}
		}
	case "cancel-work":
		w.cancel.Store(true)
	case "ts-cancel":
		w.cancelTailscale()
	case "tailscale-install":
		w.startTailscaleOnboarding()
	case "next":
		if w.page == pageWelcome {
			w.page = pageChecks
			w.startChecks(false)
		} else if w.page == pageChecks {
			w.page = pageFolder
			if w.edit != 0 {
				procSetFocus.Call(w.edit)
			}
		}
	case "back":
		if w.page == pageChecks {
			w.page = pageWelcome
		} else if w.page == pageFolder {
			w.page = pageChecks
		}
	case "recheck":
		w.startChecks(true)
	case "tailscale-dl":
		procShellExecuteW.Call(0, uintptr(unsafe.Pointer(wstr("open"))),
			uintptr(unsafe.Pointer(wstr(TailscaleDLPage))), 0, 0, swShow)
	case "browse":
		if dir := browseForFolder(w.hwnd, w.editText()); dir != "" && w.edit != 0 {
			procSetWindowTextW.Call(w.edit, uintptr(unsafe.Pointer(wstr(dir))))
			w.folderError = ""
		}
	case "install":
		ws, err := ValidateWorkspace(w.editText(), w.paths.forbiddenWorkspaceDirs())
		if err != nil {
			w.folderError = err.Error()
			return
		}
		w.folderError = ""
		w.opts.Workspace = ws
		w.paths.Workspace = ws
		w.startInstall()
	case "uninstall":
		w.opts.KeepData = w.keepData
		w.opts.RemoveUser = w.removeUser
		w.startUninstall()
	case "chk-keep":
		w.keepData = !w.keepData
	case "chk-remove":
		w.removeUser = !w.removeUser
	case "retry":
		w.errText = ""
		if w.opts.Uninstall {
			w.page = pageUninstallConfirm
		} else {
			w.page = pageChecks
			w.startChecks(false)
		}
	}
}

func (w *wizard) tsLogger() *tsLogger {
	if w.tsLog == nil {
		w.tsLog = &tsLogger{paths: w.paths}
	}
	return w.tsLog
}

// startChecks runs the PC checks. manual=true is the explicit
// recheck buttons (logged to setup.log); after a successful
// Tailscale onboarding it also drives the automatic advance.
func (w *wizard) startChecks(manual bool) {
	if w.checksBusy || w.tsBusy {
		return
	}
	w.checksBusy = true
	opts := w.opts
	go func() {
		checks, ip := runChecks(opts)
		w.post(func() {
			w.checks = checks
			w.tailnetIP = ip
			w.checksBusy = false
			if manual {
				w.tsLogger().logf("manual recheck: tailscaleNeedsSetup=%v tailnetIP=%q blocking=%q",
					w.tailscaleNeedsSetup(), ip, checksBlocking(checks))
			}
			if w.tsAutoAdvance {
				w.tsAutoAdvance = false
				if w.page == pageChecks && checksBlocking(checks) == "" {
					// Onboarding succeeded and nothing else blocks:
					// continue the wizard automatically.
					w.tsStatus = ""
					w.tsProgress = -1
					w.page = pageFolder
					if w.edit != 0 {
						procSetFocus.Call(w.edit)
					}
				} else if w.page == pageChecks && w.tailscaleNeedsSetup() {
					w.tsStatus = "Tailscale reported connected, but the re-check still fails — " +
						"give it a few seconds, then click 'I already installed it - recheck'."
					w.tsStatusKind = "warn"
					w.tsProgress = -1
				} else if w.page == pageChecks {
					w.tsStatus = "✓ Tailscale connected (" + ip + "). " +
						"Fix the remaining checks above, then click Continue."
					w.tsStatusKind = "ok"
					w.tsProgress = -1
				}
			} else if !w.tailscaleNeedsSetup() {
				// Tailscale is fine now (e.g. manual install +
				// recheck): drop any stale onboarding guidance.
				w.tsStatus = ""
				w.tsProgress = -1
			}
		}, wmAppChecks)
	}()
}

// startTailscaleOnboarding runs download -> signature check ->
// installer -> sign-in poll on a goroutine (see
// tailscale_windows.go), reporting status/progress to the Checks
// page. On success it re-runs checks and auto-advances.
func (w *wizard) startTailscaleOnboarding() {
	if w.tsBusy || w.checksBusy {
		return
	}
	ctx, cancel := context.WithCancel(context.Background())
	w.tsBusy = true
	w.tsCancel = cancel
	w.tsAutoAdvance = false
	w.tsStatus = "Starting Tailscale setup…"
	w.tsStatusKind = "info"
	w.tsProgress = -1
	paths, logger, force := w.paths, w.tsLogger(), w.tsForceInstall
	status := func(text, kind string, progress float64) {
		w.post(func() {
			w.tsStatus = text
			w.tsStatusKind = kind
			w.tsProgress = progress
		}, wmAppProgress)
	}
	go func() {
		ip, err := runTailscaleOnboarding(ctx, paths, logger, status, force)
		w.post(func() {
			w.tsBusy = false
			w.tsCancel = nil
			if errors.Is(err, tailscale.ErrPollTimeout) {
				// Signed-in never appeared: a retry should
				// reinstall rather than just reopen sign-in.
				w.tsForceInstall = true
			}
			if err == nil && ip != "" {
				w.tsForceInstall = false
				w.tailnetIP = ip
				w.tsAutoAdvance = true
				w.startChecks(false)
			}
			// On failure the engine already set a loud status with
			// manual guidance; the action buttons re-enable here.
		}, wmAppDone)
	}()
}

func (w *wizard) cancelTailscale() {
	if w.tsCancel != nil {
		w.tsCancel()
		w.tsStatus = "Cancelling Tailscale setup…"
		w.tsStatusKind = "warn"
		w.tsProgress = -1
	}
}

func (w *wizard) startInstall() {
	w.page = pageInstalling
	w.stepNames = installSteps
	w.steps = make([]stepState, len(installSteps))
	w.working = true
	w.cancel.Store(false)
	opts := w.opts
	progress := func(step int, state, detail string) {
		w.post(func() {
			if step >= 0 && step < len(w.steps) {
				w.steps[step] = stepState{state, detail}
			}
		}, wmAppProgress)
	}
	go func() {
		eng := newEngine(opts, progress, &w.cancel)
		res, err := eng.install()
		w.post(func() {
			w.working = false
			if err != nil {
				w.errText = err.Error()
				w.page = pageError
			} else {
				w.installRes = res
				w.copyState = ""
				w.promptText = ""
				w.page = pageDone
			}
		}, wmAppDone)
	}()
}

func (w *wizard) startUninstall() {
	w.page = pageUninstalling
	w.stepNames = uninstallSteps
	w.steps = make([]stepState, len(uninstallSteps))
	w.working = true
	w.cancel.Store(false)
	opts := w.opts
	progress := func(step int, state, detail string) {
		w.post(func() {
			if step >= 0 && step < len(w.steps) {
				w.steps[step] = stepState{state, detail}
			}
		}, wmAppProgress)
	}
	go func() {
		eng := newEngine(opts, progress, &w.cancel)
		res, err := eng.uninstall()
		w.post(func() {
			w.working = false
			if err != nil {
				w.errText = err.Error()
				w.page = pageError
			} else {
				w.uninstallRes = res
				w.page = pageUninstalled
			}
		}, wmAppDone)
	}()
}

// browseForFolder via SHBrowseForFolderW (classic, reliable, no COM
// interface plumbing; the modern IFileDialog would need vtable work
// for no functional gain here).
func browseForFolder(hwnd uintptr, initial string) string {
	type browseInfo struct {
		hwndOwner   uintptr
		pidlRoot    uintptr
		displayName *uint16
		title       *uint16
		flags       uint32
		callback    uintptr
		lParam      uintptr
		image       int32
	}
	display := make([]uint16, 260)
	bi := browseInfo{
		hwndOwner:   hwnd,
		displayName: &display[0],
		title:       wstr("Choose the shared folder your Muse may work in"),
		flags:       0x0001 | 0x0040 | 0x0010, // RETURNONLYFSDIRS|NEWDIALOGSTYLE|EDITBOX
	}
	// COM init for the new-style dialog.
	_ = comInit()
	defer comUninit()
	pidl, _, _ := procSHBrowseForFolderW.Call(uintptr(unsafe.Pointer(&bi)))
	if pidl == 0 {
		return ""
	}
	defer procCoTaskMemFree.Call(pidl)
	buf := make([]uint16, 1024)
	r, _, _ := procSHGetPathFromIDListW.Call(pidl, uintptr(unsafe.Pointer(&buf[0])))
	if r == 0 {
		return ""
	}
	return syscall.UTF16ToString(buf)
}

// --- painting ------------------------------------------------------------------

func (w *wizard) font(size float64, weight int, face string) uintptr {
	key := fmt.Sprintf("%.0f/%d/%s", size*w.scale, weight, face)
	if f, ok := w.fonts[key]; ok {
		return f
	}
	f, _, _ := procCreateFontW.Call(
		uintptr(int32(-w.s(size))), 0, 0, 0, uintptr(weight),
		0, 0, 0, 1, 0, 0, 5, 0, uintptr(unsafe.Pointer(wstr(face))))
	w.fonts[key] = f
	return f
}

func (w *wizard) brushFor(c rgb) uintptr {
	if b, ok := w.brush[c]; ok {
		return b
	}
	b, _, _ := procCreateSolidBrush.Call(c.colorRef())
	w.brush[c] = b
	return b
}

type canvas struct {
	hdc uintptr
	w   *wizard
}

func (c canvas) fill(r rect, col rgb) {
	procFillRect.Call(c.hdc, uintptr(unsafe.Pointer(&r)), c.w.brushFor(col))
}

func (c canvas) round(r rect, radius int, fill, border rgb) {
	brush := c.w.brushFor(fill)
	pen, _, _ := procCreatePen.Call(0, 1, border.colorRef())
	oldBrush, _, _ := procSelectObject.Call(c.hdc, brush)
	oldPen, _, _ := procSelectObject.Call(c.hdc, pen)
	procRoundRect.Call(c.hdc, uintptr(r.left), uintptr(r.top), uintptr(r.right), uintptr(r.bottom),
		uintptr(radius), uintptr(radius))
	procSelectObject.Call(c.hdc, oldBrush)
	procSelectObject.Call(c.hdc, oldPen)
	procDeleteObject.Call(pen)
}

func (c canvas) text(s string, x, y, width, height int, size float64, weight int, col rgb, flags uint32) {
	r := rect{int32(x), int32(y), int32(x + width), int32(y + height)}
	procSelectObject.Call(c.hdc, c.w.font(size, weight, "Segoe UI"))
	procSetTextColor.Call(c.hdc, col.colorRef())
	procSetBkMode.Call(c.hdc, transparentBk)
	procDrawTextW.Call(c.hdc, uintptr(unsafe.Pointer(wstr(s))), uintptr(^uint(0)>>1),
		uintptr(unsafe.Pointer(&r)), uintptr(flags|dtNoPrefix))
}

func (w *wizard) paint() {
	type paintStruct struct {
		hdc         uintptr
		erase       int32
		rcPaint     rect
		restore     int32
		incUpdate   int32
		rgbReserved [32]byte
	}
	var ps paintStruct
	hdc, _, _ := procBeginPaint.Call(w.hwnd, uintptr(unsafe.Pointer(&ps)))
	defer procEndPaint.Call(w.hwnd, uintptr(unsafe.Pointer(&ps)))

	// Double buffer.
	memDC, _, _ := procCreateCompatibleDC.Call(hdc)
	bmp, _, _ := procCreateCompatibleBM.Call(hdc, uintptr(w.winW), uintptr(w.winH))
	oldBmp, _, _ := procSelectObject.Call(memDC, bmp)
	defer func() {
		procSelectObject.Call(memDC, oldBmp)
		procDeleteObject.Call(bmp)
		procDeleteDC.Call(memDC)
	}()
	c := canvas{hdc: memDC, w: w}
	c.fill(rect{0, 0, int32(w.winW), int32(w.winH)}, colCard)

	w.paintHeader(c)
	switch w.page {
	case pageWelcome:
		w.paintWelcome(c)
	case pageChecks:
		w.paintChecks(c)
	case pageFolder:
		w.paintFolder(c)
	case pageInstalling, pageUninstalling:
		w.paintSteps(c)
	case pageDone:
		w.paintDone(c)
	case pageError:
		w.paintError(c)
	case pageUninstallConfirm:
		w.paintUninstallConfirm(c)
	case pageUninstalled:
		w.paintUninstalled(c)
	}
	for _, b := range w.buttons() {
		w.paintButton(c, b)
	}
	procBitBlt.Call(hdc, 0, 0, uintptr(w.winW), uintptr(w.winH), memDC, 0, 0, 0x00CC0020)
}

func (w *wizard) paintHeader(c canvas) {
	// Brand icon (embedded resource 1) + title; accent dot fallback.
	hInstance, _, _ := procGetModuleHandleW.Call(0)
	brandIcon, _, _ := procLoadIconW.Call(hInstance, 1)
	if brandIcon != 0 {
		// DI_NORMAL = 0x0003
		procDrawIconEx.Call(c.hdc, uintptr(w.s(42)), uintptr(w.s(20)), brandIcon,
			uintptr(w.s(40)), uintptr(w.s(40)), 0, 0, 0x0003)
	} else {
		d := w.s(14)
		brush := w.brushFor(colAccent)
		old, _, _ := procSelectObject.Call(c.hdc, brush)
		pen, _, _ := procCreatePen.Call(0, 1, colAccent.colorRef())
		oldPen, _, _ := procSelectObject.Call(c.hdc, pen)
		procEllipse.Call(c.hdc, uintptr(w.s(48)), uintptr(w.s(28)), uintptr(w.s(48)+d), uintptr(w.s(28)+d))
		procSelectObject.Call(c.hdc, old)
		procSelectObject.Call(c.hdc, oldPen)
		procDeleteObject.Call(pen)
	}
	title := "MuseME Setup"
	if w.opts.Uninstall {
		title = "Uninstall MuseME"
	}
	c.text(title, w.s(74), w.s(18), w.s(500), w.s(36), 21, 600, colText, dtSingleLine|dtVCenter)
	c.text("version "+Version, w.s(74), w.s(48), w.s(500), w.s(22), 13, 400, colFaint, dtSingleLine)
	// Page dots for install flow.
	if !w.opts.Uninstall {
		stage := map[page]int{pageWelcome: 0, pageChecks: 1, pageFolder: 2, pageInstalling: 3, pageDone: 4, pageError: 3}[w.page]
		for i := 0; i < 5; i++ {
			col := colBorder
			if i <= stage {
				col = colAccent
			}
			x := w.winW - w.s(48) - (5-i)*w.s(18)
			c.round(rect{int32(x), int32(w.s(66)), int32(x + w.s(10)), int32(w.s(70))}, w.s(4), col, col)
		}
	}
}

func (w *wizard) paintButton(c canvas, b button) {
	if b.id == "close" {
		col := colMuted
		if w.hover == b.id {
			col = colText
		}
		c.text("✕", int(b.r.left), int(b.r.top), b.r.w(), b.r.h(), 15, 400, col, dtSingleLine|dtCenter|dtVCenter)
		return
	}
	fill, border, textCol := colPanel, colBorder, colText
	if b.primary {
		fill, border, textCol = colAccent, colAccent, rgb{255, 255, 255}
	}
	if b.danger {
		fill, border, textCol = rgb{180, 40, 32}, rgb{180, 40, 32}, rgb{255, 255, 255}
	}
	if !b.enabled {
		fill, border, textCol = colPanel, colBorder, colFaint
	} else if w.hover == b.id {
		if b.primary {
			fill = rgb{38, 150, 255}
		} else if !b.danger {
			fill = rgb{48, 48, 56}
		}
	}
	if w.pressed == b.id && b.enabled {
		fill = colCode
		if b.primary || b.danger {
			textCol = colMuted
		}
	}
	c.round(b.r, w.s(10), fill, border)
	c.text(b.label, int(b.r.left), int(b.r.top), b.r.w(), b.r.h(), 15, 600, textCol,
		dtSingleLine|dtCenter|dtVCenter)
}

func (w *wizard) bodyText(c canvas, s string, y int, col rgb) int {
	c.text(s, w.s(48), y, w.winW-w.s(96), w.s(200), 15, 400, col, dtWordBreak)
	// Estimate height: ~92 chars/line at this width.
	lines := 1
	for _, para := range strings.Split(s, "\n") {
		lines += len(para) / 92
	}
	return y + lines*w.s(22)
}

func (w *wizard) paintWelcome(c canvas) {
	y := w.s(104)
	c.text("Let your Muse work on this PC — safely", w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colText, dtSingleLine)
	y += w.s(48)
	y = w.bodyText(c, "MuseME lets your Muse read and write files, run commands and (only if you allow it) control the screen on this computer, over your private Tailscale network. Nothing is exposed to the internet or your local network.", y, colMuted)
	y += w.s(18)
	bullets := []string{
		"Runs as a locked-down non-admin account (museme)",
		"Only inside one shared folder you choose",
		"Sensitive commands ask you first (approval popup)",
		"Screen control is OFF unless you turn it on in the tray",
		"Pause or stop it any time from the tray icon",
	}
	for _, b := range bullets {
		c.text("✓", w.s(52), y, w.s(24), w.s(24), 15, 600, colGreen, dtSingleLine)
		c.text(b, w.s(84), y, w.winW-w.s(132), w.s(24), 15, 400, colText, dtSingleLine|dtEndEllipsis)
		y += w.s(30)
	}
	y += w.s(10)
	w.bodyText(c, "You will need Tailscale installed and signed in on this PC — if it is missing, Setup can install it for you on the next screen. Setup takes about a minute and can be re-run any time to repair or upgrade.", y, colFaint)
}

func (w *wizard) paintChecks(c canvas) {
	y := w.s(104)
	c.text("Checking this PC", w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colText, dtSingleLine)
	y += w.s(44)
	if w.checksBusy && len(w.checks) == 0 {
		c.text("Checking…", w.s(48), y, w.s(400), w.s(28), 15, 400, colMuted, dtSingleLine)
		return
	}
	for _, chk := range w.checks {
		glyph, col := "✓", colGreen
		if !chk.OK {
			if chk.Fatal {
				glyph, col = "✕", colRed
			} else {
				glyph, col = "!", colAmber
			}
		}
		c.text(glyph, w.s(52), y, w.s(24), w.s(24), 16, 600, col, dtSingleLine)
		c.text(chk.Name, w.s(84), y, w.winW-w.s(132), w.s(22), 15, 600, colText, dtSingleLine|dtEndEllipsis)
		y += w.s(22)
		lines := (len(chk.Detail) + 94) / 95
		if lines < 1 {
			lines = 1
		}
		c.text(chk.Detail, w.s(84), y, w.winW-w.s(132), w.s(float64(lines*17)), 13.5, 400, colMuted, dtWordBreak)
		y += w.s(float64(lines*17 + 5))
	}
	w.paintTailscaleStatus(c)
}

// paintTailscaleStatus draws the onboarding status panel above the
// action row: phase/guidance text plus a progress bar while
// downloading or waiting for sign-in. Hidden until onboarding has
// something to say, so the all-OK Checks page looks as before.
func (w *wizard) paintTailscaleStatus(c canvas) {
	if w.tsStatus == "" && !w.tsBusy {
		return
	}
	panel := rect{int32(w.s(48)), int32(w.winH - w.s(204)), int32(w.winW - w.s(48)), int32(w.winH - w.s(140))}
	border := colBorder
	switch w.tsStatusKind {
	case "ok":
		border = colGreen
	case "warn":
		border = colAmber
	case "error":
		border = colRed
	}
	c.round(panel, w.s(10), colCode, border)
	textH := panel.h() - w.s(12)
	if w.tsProgress >= 0 {
		textH -= w.s(12)
	}
	c.text(w.tsStatus, int(panel.left)+w.s(16), int(panel.top)+w.s(7),
		panel.w()-w.s(32), textH, 13, 400, colText, dtWordBreak)
	if w.tsProgress >= 0 {
		prog := w.tsProgress
		if prog > 1 {
			prog = 1
		}
		track := rect{panel.left + int32(w.s(16)), panel.bottom - int32(w.s(13)),
			panel.right - int32(w.s(16)), panel.bottom - int32(w.s(9))}
		c.round(track, w.s(2), colPanel, colPanel)
		if fillW := int(float64(track.w()) * prog); fillW > 0 {
			fill := rect{track.left, track.top, track.left + int32(fillW), track.bottom}
			c.round(fill, w.s(2), colAccent, colAccent)
		}
	}
}

func (w *wizard) paintFolder(c canvas) {
	y := w.s(104)
	c.text("Shared folder", w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colText, dtSingleLine)
	y += w.s(48)
	y = w.bodyText(c, "Your Muse may read and write only inside this folder. Everything else on this PC stays out of reach. The folder is created if it does not exist.", y, colMuted)
	// Edit control sits at y=252 (syncEdit); label above it.
	c.text("Folder path", w.s(48), w.s(224), w.s(300), w.s(24), 13, 600, colFaint, dtSingleLine)
	noteY := w.s(308)
	if w.folderError != "" {
		c.text(w.folderError, w.s(48), noteY, w.winW-w.s(96), w.s(44), 14, 400, colRed, dtWordBreak)
		noteY += w.s(48)
	}
	w.bodyText(c, "Setup grants the museme account modify access to this folder, and traverse-only access (pass through, no listing) to its parent folders so it can reach it. Your own access is unchanged.", noteY, colFaint)
}

func (w *wizard) paintSteps(c canvas) {
	y := w.s(104)
	title := "Installing MuseME…"
	if w.page == pageUninstalling {
		title = "Removing MuseME…"
	}
	c.text(title, w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colText, dtSingleLine)
	y += w.s(50)
	for i, name := range w.stepNames {
		st := w.steps[i]
		glyph, col, nameCol := "○", colFaint, colMuted
		switch st.state {
		case "run":
			glyph, col, nameCol = "◐", colAccent, colText
		case "ok":
			glyph, col, nameCol = "✓", colGreen, colText
		case "warn":
			glyph, col, nameCol = "!", colAmber, colText
		case "fail":
			glyph, col, nameCol = "✕", colRed, colText
		}
		c.text(glyph, w.s(52), y, w.s(24), w.s(24), 15, 600, col, dtSingleLine)
		c.text(name, w.s(84), y, w.winW-w.s(132), w.s(24), 14.5, 400, nameCol, dtSingleLine|dtEndEllipsis)
		y += w.s(25)
		if st.state == "run" || st.state == "warn" || st.state == "fail" {
			if st.detail != "" && st.detail != name {
				c.text(st.detail, w.s(84), y-w.s(2), w.winW-w.s(132), w.s(22), 12.5, 400, colFaint, dtSingleLine|dtEndEllipsis)
				y += w.s(20)
			}
		}
	}
}

func (w *wizard) paintDone(c canvas) {
	y := w.s(104)
	c.text("✓  MuseME is installed", w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colGreen, dtSingleLine)
	res := w.installRes
	paired := res != nil && res.Paired
	heading, body := DoneScreenText(paired)
	c.text(heading, w.s(48), w.s(150), w.winW-w.s(96), w.s(28), 16, 600, colText, dtSingleLine|dtEndEllipsis)
	c.text(body, w.s(48), w.s(182), w.winW-w.s(96), w.s(44), 14, 400, colMuted, dtWordBreak)

	// The prompt itself is the selectable read-only EDIT positioned
	// by syncEdit over promptRect; the Copy button is in the footer.
	// Paint a panel behind it so any gap reads as one box.
	pr := w.promptRect()
	c.round(rect{pr.left - int32(w.s(1)), pr.top - int32(w.s(1)),
		pr.right + int32(w.s(1)), pr.bottom + int32(w.s(1))}, w.s(10), colCode, colBorder)

	if res == nil {
		return
	}
	lines := []string{
		"Shared folder:  " + res.Workspace,
		"Agent address:  https://" + res.Addr + "  (Tailscale only)  •  Certificate:  " +
			ShortFingerprint(res.Fingerprint) + "…",
		"Approvals ON  •  Screen control OFF  •  Watchdog ON",
	}
	if len(res.Warnings) > 0 {
		lines = append(lines, fmt.Sprintf("⚠ Finished with %d warning(s) — see setup.log in the agent folder.", len(res.Warnings)))
	}
	boxY := int(pr.bottom) + w.s(14)
	boxH := w.s(float64(24 + len(lines)*24))
	c.round(rect{int32(w.s(48)), int32(boxY), int32(w.winW - w.s(48)), int32(boxY + boxH)}, w.s(10), colCode, colBorder)
	ly := boxY + w.s(12)
	for i, l := range lines {
		col := colMuted
		if i == len(lines)-1 && len(res.Warnings) > 0 {
			col = colAmber
		}
		c.text(l, w.s(68), ly, w.winW-w.s(136), w.s(24), 13.5, 400, col, dtSingleLine|dtEndEllipsis)
		ly += w.s(24)
	}
}

func (w *wizard) paintError(c canvas) {
	y := w.s(104)
	c.text("✕  Something went wrong", w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colRed, dtSingleLine)
	y += w.s(52)
	c.round(rect{int32(w.s(48)), int32(y), int32(w.winW - w.s(48)), int32(w.winH - w.s(120))}, w.s(10), colCode, colBorder)
	c.text(w.errText, w.s(68), y+w.s(16), w.winW-w.s(136), w.winH-w.s(120)-y-w.s(32), 14, 400, colText, dtWordBreak)
}

func (w *wizard) paintUninstallConfirm(c canvas) {
	y := w.s(104)
	c.text("Remove MuseME from this PC?", w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colText, dtSingleLine)
	y += w.s(50)
	y = w.bodyText(c, "This stops the agent and tray, removes their scheduled tasks, firewall rule and program folders ("+w.paths.AgentDir+", "+w.paths.TrayDir+").", y, colMuted)
	y += w.s(14)
	y = w.bodyText(c, "Your shared folder and everything in it are never deleted.", y, colText)

	keep, remove := w.checkboxRects()
	w.paintCheckbox(c, keep, w.keepData, "Copy audit and setup logs into the shared folder first")
	w.paintCheckbox(c, remove, w.removeUser, "Also remove the 'museme' service account")
	c.text("Pairing keys and configuration are removed either way. Reinstalling later creates a fresh pairing.", w.s(48), w.s(404), w.winW-w.s(96), w.s(44), 13.5, 400, colFaint, dtWordBreak)
}

func (w *wizard) paintCheckbox(c canvas, r rect, checked bool, label string) {
	box := rect{r.left, r.top + int32(w.s(8)), r.left + int32(w.s(24)), r.top + int32(w.s(32))}
	fill, border := colPanel, colBorder
	if checked {
		fill, border = colAccent, colAccent
	}
	c.round(box, w.s(6), fill, border)
	if checked {
		c.text("✓", int(box.left), int(box.top), box.w(), box.h(), 14, 600, rgb{255, 255, 255},
			dtSingleLine|dtCenter|dtVCenter)
	}
	c.text(label, int(r.left)+w.s(38), int(r.top), r.w()-w.s(38), r.h(), 15, 400, colText,
		dtSingleLine|dtVCenter|dtEndEllipsis)
}

func (w *wizard) paintUninstalled(c canvas) {
	y := w.s(104)
	c.text("✓  MuseME removed", w.s(48), y, w.winW-w.s(96), w.s(34), 19, 600, colGreen, dtSingleLine)
	y += w.s(52)
	res := w.uninstallRes
	lines := []string{"The agent, tray, tasks and firewall rule are gone."}
	if res != nil {
		lines = append(lines, "Shared folder kept: "+res.Workspace)
		if res.BackupDir != "" {
			lines = append(lines, "Logs backed up to: "+res.BackupDir)
		}
		if res.UserRemoved {
			lines = append(lines, "The museme account was removed.")
		} else {
			lines = append(lines, "The museme account was kept (harmless; remove it in Windows user settings if you wish).")
		}
		for _, warn := range res.Warnings {
			lines = append(lines, "Note: "+warn)
		}
	}
	for _, l := range lines {
		y = w.bodyText(c, "•  "+l, y, colMuted)
		y += w.s(8)
	}
}
