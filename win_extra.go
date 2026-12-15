package main

import (
	"sync"
	"unsafe"
)

// Win32 calls for cursor hiding, the clipboard and message-only windows.

var (
	procSetSystemCursor            = user32.NewProc("SetSystemCursor")
	procCreateCursor               = user32.NewProc("CreateCursor")
	procDestroyCursor              = user32.NewProc("DestroyCursor")
	procSystemParametersInfoW      = user32.NewProc("SystemParametersInfoW")
	procRegisterClassExW           = user32.NewProc("RegisterClassExW")
	procCreateWindowExW            = user32.NewProc("CreateWindowExW")
	procDefWindowProcW             = user32.NewProc("DefWindowProcW")
	procPostMessageW               = user32.NewProc("PostMessageW")
	procAddClipboardFormatListener = user32.NewProc("AddClipboardFormatListener")
	procOpenClipboard              = user32.NewProc("OpenClipboard")
	procCloseClipboard             = user32.NewProc("CloseClipboard")
	procEmptyClipboard             = user32.NewProc("EmptyClipboard")
	procGetClipboardData           = user32.NewProc("GetClipboardData")
	procSetClipboardData           = user32.NewProc("SetClipboardData")
	procGlobalAlloc                = kernel32.NewProc("GlobalAlloc")
	procGlobalFree                 = kernel32.NewProc("GlobalFree")
	procGlobalLock                 = kernel32.NewProc("GlobalLock")
	procGlobalUnlock               = kernel32.NewProc("GlobalUnlock")
	procGlobalSize                 = kernel32.NewProc("GlobalSize")
)

const (
	spiSetCursors     = 0x0057
	wmClipboardUpdate = 0x031D
	wmApp             = 0x8000
	cfUnicodeText     = 13
	gmemMoveable      = 0x0002
	hwndMessage       = ^uintptr(2) // (HWND)-3
	maxClipboardBytes = 900 << 10
)

type wndClassEx struct {
	CbSize     uint32
	Style      uint32
	WndProc    uintptr
	ClsExtra   int32
	WndExtra   int32
	Instance   uintptr
	Icon       uintptr
	Cursor     uintptr
	Background uintptr
	MenuName   *uint16
	ClassName  *uint16
	IconSm     uintptr
}

// The standard system cursors (OCR_*), all of which are swapped for a blank
// one while the pointer is on the other machine.
var cursorIDs = []uintptr{32512, 32513, 32514, 32515, 32516, 32642, 32643, 32644, 32645, 32646, 32648, 32649, 32650, 32651}

var cursorMu sync.Mutex

func hideSystemCursors() bool {
	cursorMu.Lock()
	defer cursorMu.Unlock()
	and := make([]byte, 32*32/8)
	for i := range and {
		and[i] = 0xFF // AND mask all ones + XOR mask all zeros = transparent
	}
	xor := make([]byte, 32*32/8)
	ok := true
	for _, id := range cursorIDs {
		h, _, _ := procCreateCursor.Call(moduleHandle(), 0, 0, 32, 32,
			uintptr(unsafe.Pointer(&and[0])), uintptr(unsafe.Pointer(&xor[0])))
		if h == 0 {
			ok = false
			continue
		}
		if r, _, _ := procSetSystemCursor.Call(h, id); r == 0 {
			procDestroyCursor.Call(h)
			ok = false
		}
	}
	return ok
}

// restoreSystemCursors reloads the user's cursor scheme.
func restoreSystemCursors() {
	cursorMu.Lock()
	defer cursorMu.Unlock()
	procSystemParametersInfoW.Call(spiSetCursors, 0, 0, 0)
}
