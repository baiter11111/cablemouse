package main

import (
	"log"
	"os"
	"path/filepath"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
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

// restoreSystemCursors reloads the cursor scheme, then checks that the arrow
// really is visible again. On the receiving PC this runs as SYSTEM, where
// reloading the scheme has been seen to leave the blank cursors in place, so
// if the arrow is still blank the standard Windows cursors are loaded from
// their files instead.
func restoreSystemCursors() {
	cursorMu.Lock()
	defer cursorMu.Unlock()
	r, _, err := procSystemParametersInfoW.Call(spiSetCursors, 0, 0, 0)
	if r == 0 {
		log.Printf("reloading the cursor scheme failed: %v", err)
	}
	if !arrowIsBlank() {
		return
	}
	log.Printf("the pointer was still blank after reloading the cursor scheme; loading the standard cursors")
	loadDefaultCursors()
	if arrowIsBlank() {
		log.Printf("the pointer is still blank after loading the standard cursors")
	}
}

// restoreIfBlank brings the pointer back if a previous run left it blank.
func restoreIfBlank() {
	if arrowIsBlank() {
		log.Printf("found the pointer blank at startup; restoring it")
		restoreSystemCursors()
	}
}

// The standard Windows cursor file for each OCR_* id.
var defaultCursorFiles = map[uintptr]string{
	32512: "aero_arrow.cur", 32513: "beam_i.cur", 32514: "aero_busy.ani",
	32515: "cross_i.cur", 32516: "aero_up.cur", 32642: "aero_nwse.cur",
	32643: "aero_nesw.cur", 32644: "aero_ew.cur", 32645: "aero_ns.cur",
	32646: "aero_move.cur", 32648: "aero_unavail.cur", 32649: "aero_link.cur",
	32650: "aero_working.ani", 32651: "aero_helpsel.cur",
}

func loadDefaultCursors() {
	root := os.Getenv("SystemRoot")
	if root == "" {
		root = `C:\Windows`
	}
	for id, name := range defaultCursorFiles {
		path := windows.StringToUTF16Ptr(filepath.Join(root, "Cursors", name))
		h, _, err := procLoadImageW.Call(0, uintptr(unsafe.Pointer(path)), imageCursor, 0, 0, lrLoadFromFile|lrDefaultSize)
		if h == 0 {
			log.Printf("cannot load %s: %v", name, err)
			continue
		}
		if r, _, err := procSetSystemCursor.Call(h, id); r == 0 {
			log.Printf("cannot set %s: %v", name, err)
			procDestroyCursor.Call(h)
		}
	}
}

var (
	procLoadCursorW   = user32.NewProc("LoadCursorW")
	procLoadImageW    = user32.NewProc("LoadImageW")
	procGetIconInfo   = user32.NewProc("GetIconInfo")
	procGetBitmapBits = gdi32.NewProc("GetBitmapBits")
	procDeleteObject  = gdi32.NewProc("DeleteObject")
)

const (
	imageCursor    = 2
	lrLoadFromFile = 0x0010
	lrDefaultSize  = 0x0040
)

// arrowIsBlank reports whether the system arrow is the transparent cursor
// hideSystemCursors puts in: a monochrome cursor whose AND mask is all ones
// and whose XOR mask is all zeros.
func arrowIsBlank() bool {
	h, _, _ := procLoadCursorW.Call(0, 32512)
	if h == 0 {
		return false
	}
	var ii struct {
		FIcon    int32
		XHotspot uint32
		YHotspot uint32
		HbmMask  uintptr
		HbmColor uintptr
	}
	if r, _, _ := procGetIconInfo.Call(h, uintptr(unsafe.Pointer(&ii))); r == 0 {
		return false
	}
	defer func() {
		if ii.HbmMask != 0 {
			procDeleteObject.Call(ii.HbmMask)
		}
		if ii.HbmColor != 0 {
			procDeleteObject.Call(ii.HbmColor)
		}
	}()
	if ii.HbmColor != 0 || ii.HbmMask == 0 {
		return false // a colour cursor: never ours
	}
	buf := make([]byte, 64*64*2/8) // large enough for a 64x64 monochrome cursor
	n, _, _ := procGetBitmapBits.Call(ii.HbmMask, uintptr(len(buf)), uintptr(unsafe.Pointer(&buf[0])))
	if n == 0 || n%2 != 0 {
		return false
	}
	half := int(n) / 2 // the AND mask, then the XOR mask
	for i := 0; i < half; i++ {
		if buf[i] != 0xFF || buf[half+i] != 0 {
			return false
		}
	}
	return true
}

var procGetCursorInfo = user32.NewProc("GetCursorInfo")

// Windows sometimes does not draw the pointer on the receiving PC at all
// (GetCursorInfo reports it as not showing), and input injected with
// SendInput does not change that, with or without a mouse plugged in there.
// While Mouse Keys (an accessibility feature) is on, Windows draws it. So
// while the pointer is on this machine and not showing, cablemouse turns
// Mouse Keys on, for this session only (nothing is saved). The one side
// effect: with Num Lock off, the number pad moves the pointer.

const (
	spiGetMouseKeys = 0x0036
	spiSetMouseKeys = 0x0037
	mkfMouseKeysOn  = 0x00000001
	mkfAvailable    = 0x00000002
)

type mouseKeys struct {
	CbSize         uint32
	Flags          uint32
	MaxSpeed       uint32
	TimeToMaxSpeed uint32
	CtrlSpeed      uint32
	Reserved1      uint32
	Reserved2      uint32
}

var mouseKeysMu sync.Mutex

// pointerShowing reports whether Windows is drawing the pointer.
func pointerShowing() (showing bool, flags uint32, ok bool) {
	var ci struct {
		CbSize uint32
		Flags  uint32
		Cursor uintptr
		Pt     point
	}
	ci.CbSize = uint32(unsafe.Sizeof(ci))
	r, _, _ := procGetCursorInfo.Call(uintptr(unsafe.Pointer(&ci)))
	return ci.Flags&1 != 0, ci.Flags, r != 0
}

// ensurePointerDrawn turns Mouse Keys on if Windows is not drawing the
// pointer. With refresh, Mouse Keys is switched off and on again even if it
// is already on: Windows starts drawing the pointer when Mouse Keys comes
// on, but stops again when a mouse is unplugged, and leaving Mouse Keys on
// does not bring it back. (Once Mouse Keys is on, Windows may report the
// pointer as not showing even while it draws it, so refreshing is left to
// moments that call for it: the pointer arriving, or a mouse coming or
// going.)
func ensurePointerDrawn(refresh bool, why string) {
	showing, _, ok := pointerShowing()
	if !ok || showing {
		return
	}
	mouseKeysMu.Lock()
	defer mouseKeysMu.Unlock()
	var mk mouseKeys
	mk.CbSize = uint32(unsafe.Sizeof(mk))
	if r, _, err := procSystemParametersInfoW.Call(spiGetMouseKeys, uintptr(mk.CbSize), uintptr(unsafe.Pointer(&mk)), 0); r == 0 {
		log.Printf("cannot read the Mouse Keys setting: %v", err)
		return
	}
	on := mk.Flags&mkfMouseKeysOn != 0
	if on && !refresh {
		return
	}
	if on {
		off := mk
		off.Flags &^= mkfMouseKeysOn
		if r, _, err := procSystemParametersInfoW.Call(spiSetMouseKeys, uintptr(off.CbSize), uintptr(unsafe.Pointer(&off)), 0); r == 0 {
			log.Printf("cannot switch Mouse Keys off to refresh it: %v", err)
			return
		}
		time.Sleep(10 * time.Millisecond) // long enough for Windows to see the change
	}
	mk.Flags |= mkfMouseKeysOn | mkfAvailable
	if r, _, err := procSystemParametersInfoW.Call(spiSetMouseKeys, uintptr(mk.CbSize), uintptr(unsafe.Pointer(&mk)), 0); r == 0 {
		log.Printf("cannot turn on Mouse Keys: %v", err)
		return
	}
	if on {
		log.Printf("Windows was not drawing the pointer (%s); switched Mouse Keys off and on so it shows", why)
	} else {
		log.Printf("Windows was not drawing the pointer (%s); turned on Mouse Keys so it shows", why)
	}
}

var procGetRawInputDeviceList = user32.NewProc("GetRawInputDeviceList")

// mouseCount is how many mice Windows knows about, or -1 if it cannot tell.
// It changes when a mouse or trackpad is plugged in or out.
func mouseCount() int {
	type rawInputDeviceList struct {
		Device uintptr
		Type   uint32
	}
	size := unsafe.Sizeof(rawInputDeviceList{})
	for try := 0; try < 3; try++ {
		var num uint32
		if r, _, _ := procGetRawInputDeviceList.Call(0, uintptr(unsafe.Pointer(&num)), size); int32(r) != 0 {
			return -1
		}
		if num == 0 {
			return 0
		}
		list := make([]rawInputDeviceList, num)
		r, _, _ := procGetRawInputDeviceList.Call(uintptr(unsafe.Pointer(&list[0])), uintptr(unsafe.Pointer(&num)), size)
		if int32(r) < 0 {
			continue // a device came or went in between; ask again
		}
		mice := 0
		for _, d := range list[:r] {
			if d.Type == 0 { // RIM_TYPEMOUSE
				mice++
			}
		}
		return mice
	}
	return -1
}
