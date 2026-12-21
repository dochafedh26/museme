//go:build windows

// Pairing UI: "Pair a Muse..." asks the agent to open a 10-minute
// pairing window and shows the pairing code in a small window with
// a selectable read-only text field and a Copy button (Win32
// clipboard). "Revoke paired Muse" confirms via the modern popup,
// then tells the agent to clear the paired key.
//
// The code window deliberately does NOT use the approval popup
// component or its promptMu queue: it may stay open while the user
// pastes the code into their Muse, and the pairing confirmation
// popup must still be able to appear in front of it. It runs its
// own message loop on its own thread and auto-closes at expiry.
package main

import (
	"fmt"
	"runtime"
	"sync"
	"syscall"
	"time"
	"unsafe"

	"museme/internal/netdetect"
)

var (
	procOpenClipboard    = user32.NewProc("OpenClipboard")
	procEmptyClipboard   = user32.NewProc("EmptyClipboard")
	procSetClipboardData = user32.NewProc("SetClipboardData")
	procCloseClipboard   = user32.NewProc("CloseClipboard")
	procSendMessageW     = user32.NewProc("SendMessageW")
	procSetWindowTextW   = user32.NewProc("SetWindowTextW")
	procGlobalAlloc      = kernel32.NewProc("GlobalAlloc")
	procGlobalLock       = kernel32.NewProc("GlobalLock")
	procGlobalUnlock     = kernel32.NewProc("GlobalUnlock")
	procGlobalFree       = kernel32.NewProc("GlobalFree")
	procRtlMoveMemory    = kernel32.NewProc("RtlMoveMemory")
	procGetStockObject   = gdi32.NewProc("GetStockObject")
)

const (
	cfUnicodeText   = 13
	gmemMoveable    = 0x0002
	wsCaption       = 0x00C00000
	wsSysMenu       = 0x00080000
	wsChild         = 0x40000000
	wsVisible       = 0x10000000
	wsTabStop       = 0x00010000
	wsBorder        = 0x00800000
	wsVScroll       = 0x00200000
	esMultiline     = 0x0004
	esAutoVScroll   = 0x0040
	esReadOnly      = 0x0800
	bsPushButton    = 0x0000
	bsDefPushButton = 0x0001
	emSetSel        = 0x00B1
	wmSetFont       = 0x0030
	defaultGUIFont  = 17

	pairEditID  = 201
	pairCopyID  = 202
	pairCloseID = 203
	pairTimerID = 88
	pairClass   = "MuseMEPairWindow"
)

// copyToClipboard puts text on the Windows clipboard as
// CF_UNICODETEXT. Returns false if the clipboard stayed busy.
func copyToClipboard(text string) bool {
	encoded, err := syscall.UTF16FromString(text)
	if err != nil {
		return false
	}
	for attempt := 0; attempt < 10; attempt++ {
		if ret, _, _ := procOpenClipboard.Call(hwnd); ret != 0 {
			break
		}
		if attempt == 9 {
			return false
		}
		time.Sleep(20 * time.Millisecond)
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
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
	if ret, _, _ := procSetClipboardData.Call(cfUnicodeText, mem); ret == 0 {
		procGlobalFree.Call(mem)
		return false
	}
	// Ownership of mem passed to the clipboard; do not free.
	return true
}

// startPairing is the "Pair a Muse..." menu action.
func startPairing() {
	// Reserve the card slot before the API call so a double-click
	// cannot open two windows (the second would rotate the token
	// and invalidate the first code).
	pairCard.mu.Lock()
	if pairCard.open {
		pairCard.mu.Unlock()
		balloon("MuseME pairing", "A pairing code window is already open.")
		return
	}
	pairCard.open = true
	pairCard.mu.Unlock()
	release := func() {
		pairCard.mu.Lock()
		pairCard.open = false
		pairCard.mu.Unlock()
	}
	// Pairing must use the current tailnet IP, not whatever was in
	// tray.json at tray start: re-detect now (also updates
	// tray.json + balloons on change) before opening the window.
	addrChanged := refreshAddrOnce()
	out, err := apiCall("POST", "/v1/pair/window", map[string]any{})
	if err != nil {
		release()
		if addrChanged {
			// Agent still bound to the old IP; it rebinds on
			// restart (watchdog). A fresh code after that will
			// carry the new address.
			balloon("MuseME pairing",
				"Tailnet address just changed and the agent has not rebound yet. "+
					"Wait for the agent to restart, then pair again.")
		} else {
			balloon("MuseME pairing", "Could not open pairing window: "+err.Error())
		}
		return
	}
	code, _ := out["code"].(string)
	expiresText, _ := out["expires_at"].(string)
	if code != "" {
		// The agent mints the code with the address it resolved at
		// its own start, which may predate a tailnet IP change.
		// The window was just opened through the tray's current
		// addr, so that addr is proven reachable: rewrite the code
		// to it (fingerprint/token/expiry untouched) so the copied
		// code always carries the current IP.
		if rewritten, rerr := netdetect.RewritePairingCodeAddr(code, cfgSnapshot().Addr); rerr == nil {
			code = rewritten
		} else {
			trayLogf("pairing: could not rewrite code addr: %v", rerr)
		}
	}
	if code == "" {
		release()
		balloon("MuseME pairing", "Agent returned no pairing code.")
		return
	}
	expires, _ := time.Parse(time.RFC3339, expiresText)
	if expires.IsZero() {
		expires = time.Now().Add(10 * time.Minute)
	}
	showPairCard(code, expires)
}

// confirmRevokePairing is the "Revoke paired Muse" menu action.
func confirmRevokePairing() {
	st.mu.Lock()
	paired, fp := st.paired, st.clientKeyFP
	st.mu.Unlock()
	if !paired {
		balloon("MuseME", "No Muse is paired.")
		return
	}
	if !showPrompt(promptSpec{
		title:    "Revoke paired Muse",
		subtitle: "The paired Muse will lose access immediately",
		body: "Your Muse will no longer be able to reach this PC until " +
			"you pair again from this tray. Any open pairing code is " +
			"cancelled too.",
		code:          "Paired key fingerprint (SHA256):\n" + fp,
		approveLabel:  "Revoke",
		denyLabel:     "Cancel",
		glyph:         "⛔",
		accent:        colRed,
		timeout:       60 * time.Second,
		fallbackText:  "Revoke the paired Muse? It will lose access to this PC immediately.",
		fallbackTitle: "MuseME pairing",
	}) {
		return
	}
	if _, err := apiCall("POST", "/v1/pair/revoke", map[string]any{}); err != nil {
		balloon("MuseME pairing", "Revoke failed: "+err.Error())
		return
	}
	balloon("MuseME pairing", "Paired Muse revoked.")
}

// --- Pairing code window -----------------------------------------------------

var pairCard struct {
	mu      sync.Mutex
	open    bool
	hwnd    uintptr
	edit    uintptr
	copyBtn uintptr
	code    string
	expires time.Time
}

var (
	pairClassOnce sync.Once
	pairClassOK   bool
)

// showPairCard displays the code and blocks (on its own thread)
// until the user closes it or it expires.
// showPairCard takes over the pairCard.open reservation made by
// startPairing and releases it on every exit path.
func showPairCard(code string, expires time.Time) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	defer func() {
		pairCard.mu.Lock()
		pairCard.open = false
		pairCard.hwnd = 0
		pairCard.code = ""
		pairCard.mu.Unlock()
	}()

	hInstance, _, _ := procGetModuleHandleW.Call(0)
	pairClassOnce.Do(func() {
		cursor, _, _ := procLoadCursorW.Call(0, idcArrow)
		wc := wndClassEx{
			cbSize:        uint32(unsafe.Sizeof(wndClassEx{})),
			lpfnWndProc:   syscall.NewCallback(pairWndProc),
			hInstance:     hInstance,
			hCursor:       cursor,
			lpszClassName: utf16(pairClass),
		}
		ret, _, _ := procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
		pairClassOK = ret != 0
	})
	if !pairClassOK {
		// Never lose the code: copy it and say so.
		if copyToClipboard(code) {
			balloon("MuseME pairing", "Pairing code copied to clipboard. Paste it into your Muse within 10 minutes.")
		} else {
			messageBox("Pairing code (valid 10 minutes):\n\n"+code, "Pair a Muse", mbIconWarning|mbSetForeground|mbTopMost)
		}
		return
	}

	sw, sh := screenSize()
	winW, winH := 580, 360
	h, _, _ := procCreateWindowExW.Call(wsExTopMost,
		uintptr(unsafe.Pointer(utf16(pairClass))),
		uintptr(unsafe.Pointer(utf16("Pair a Muse"))),
		wsOverlapped|wsCaption|wsSysMenu,
		uintptr((sw-winW)/2), uintptr((sh-winH)/2),
		uintptr(winW), uintptr(winH), 0, 0, hInstance, 0)
	if h == 0 {
		if copyToClipboard(code) {
			balloon("MuseME pairing", "Pairing code copied to clipboard. Paste it into your Muse within 10 minutes.")
		}
		return
	}

	font, _, _ := procGetStockObject.Call(defaultGUIFont)
	child := func(class, text string, style uint32, x, y, w, hh int, id uintptr) uintptr {
		c, _, _ := procCreateWindowExW.Call(0,
			uintptr(unsafe.Pointer(utf16(class))),
			uintptr(unsafe.Pointer(utf16(text))),
			uintptr(style), uintptr(x), uintptr(y), uintptr(w), uintptr(hh),
			h, id, hInstance, 0)
		if c != 0 && font != 0 {
			procSendMessageW.Call(c, wmSetFont, font, 1)
		}
		return c
	}
	child("STATIC",
		"Copy this pairing code and paste it into your Muse. "+
			"It expires in 10 minutes and can be used once. "+
			"Your Muse will ask you to confirm pairing here before anything is connected.",
		wsChild|wsVisible, 20, 16, winW-56, 48, 0)
	edit := child("EDIT", code,
		wsChild|wsVisible|wsTabStop|wsBorder|wsVScroll|esMultiline|esAutoVScroll|esReadOnly,
		20, 72, winW-56, 120, pairEditID)
	child("STATIC",
		fmt.Sprintf("Expires at %s. Keep this window open or close it — "+
			"the code stays valid until it expires or is used.", expires.Local().Format("15:04:05")),
		wsChild|wsVisible, 20, 204, winW-56, 36, 0)
	copyBtn := child("BUTTON", "Copy code",
		wsChild|wsVisible|wsTabStop|bsDefPushButton, 20, 252, 160, 38, pairCopyID)
	child("BUTTON", "Close",
		wsChild|wsVisible|wsTabStop|bsPushButton, winW-56-140, 252, 140, 38, pairCloseID)

	pairCard.mu.Lock()
	pairCard.hwnd = h
	pairCard.edit = edit
	pairCard.copyBtn = copyBtn
	pairCard.code = code
	pairCard.expires = expires
	pairCard.mu.Unlock()

	procShowWindow.Call(h, 5) // SW_SHOW
	procSetForegroundWindow.Call(h)
	if edit != 0 {
		procSetFocus.Call(edit)
		procSendMessageW.Call(edit, emSetSel, 0, ^uintptr(0)) // select all
	}
	procSetTimer.Call(h, pairTimerID, 1000, 0)

	var m msg
	for {
		ret, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(ret) <= 0 {
			break
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func pairWndProc(h uintptr, message uint32, wParam, lParam uintptr) uintptr {
	switch message {
	case wmCommand:
		switch wParam & 0xffff {
		case pairCopyID:
			pairCard.mu.Lock()
			code, btn := pairCard.code, pairCard.copyBtn
			pairCard.mu.Unlock()
			if copyToClipboard(code) {
				if btn != 0 {
					procSetWindowTextW.Call(btn, uintptr(unsafe.Pointer(utf16("Copied ✓"))))
				}
				balloon("MuseME pairing", "Pairing code copied. Paste it into your Muse.")
			} else {
				balloon("MuseME pairing", "Copy failed — select the code and press Ctrl+C.")
			}
			return 0
		case pairCloseID:
			procDestroyWindow.Call(h)
			return 0
		}
	case wmTimer:
		if wParam == pairTimerID {
			pairCard.mu.Lock()
			expired := !time.Now().Before(pairCard.expires)
			pairCard.mu.Unlock()
			if expired {
				procDestroyWindow.Call(h)
			}
			return 0
		}
	case wmClose:
		procDestroyWindow.Call(h)
		return 0
	case wmDestroy:
		procKillTimer.Call(h, pairTimerID)
		procPostQuitMessage.Call(0)
		return 0
	}
	ret, _, _ := procDefWindowProcW.Call(h, uintptr(message), wParam, lParam)
	return ret
}
