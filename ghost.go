package main

import (
	"fmt"
	"path/filepath"
	"strings"
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The drag ghost: while a file drag continues on this machine (it crossed
// over from the other one and the button is still held), a small window
// with the file's icon and name follows the pointer, so you can see that
// something is being carried. It ignores clicks, so the drop goes to
// whatever is under the pointer.

var (
	procSetTimer       = user32.NewProc("SetTimer")
	procKillTimer      = user32.NewProc("KillTimer")
	procBeginPaint     = user32.NewProc("BeginPaint")
	procEndPaint       = user32.NewProc("EndPaint")
	procFillRect       = user32.NewProc("FillRect")
	procDrawIconEx     = user32.NewProc("DrawIconEx")
	procDrawTextW      = user32.NewProc("DrawTextW")
	procInvalidateRect = user32.NewProc("InvalidateRect")
	procDestroyIcon    = user32.NewProc("DestroyIcon")
	gdi32              = windows.NewLazySystemDLL("gdi32.dll")
	procCreateSolidBr  = gdi32.NewProc("CreateSolidBrush")
	procSetBkMode      = gdi32.NewProc("SetBkMode")
	procSetTextColor   = gdi32.NewProc("SetTextColor")
	procSelectObject   = gdi32.NewProc("SelectObject")
	procGetStockObject = gdi32.NewProc("GetStockObject")
	procSHGetFileInfoW = shell32.NewProc("SHGetFileInfoW")
)

const (
	wsExTransparent = 0x00000020
	wmPaint         = 0x000F
	wmTimer         = 0x0113
	wmGhostShow     = wmApp + 5
	wmGhostHide     = wmApp + 6
	wmGhostLabel    = wmApp + 7
	ghostW          = 240
	ghostH          = 64
	dtCenter        = 0x0001
	dtEndEllipsis   = 0x8000
	dtSingleLine    = 0x0020
	defaultGUIFont  = 17
	shgfiIcon       = 0x100
	shgfiUseAttrs   = 0x10
	fileAttrNormal  = 0x80
	fileAttrDir     = 0x10
)

type shFileInfo struct {
	Icon        uintptr
	IconIndex   int32
	Attributes  uint32
	DisplayName [260]uint16
	TypeName    [80]uint16
}

type paintStruct struct {
	Hdc       uintptr
	Erase     int32
	Paint     rect
	Restore   int32
	IncUpdate int32
	Reserved  [32]byte
}

var (
	ghostHwnd  uintptr
	ghostMu    sync.Mutex
	ghostText  = "Files"
	ghostIcon  uintptr
	ghostBrush uintptr
)

// makeGhost creates the (hidden) ghost window on the calling thread, which
// must run a message loop (the hook thread does).
func makeGhost() {
	cls := windows.StringToUTF16Ptr("cablemouse-ghost")
	wc := wndClassEx{WndProc: windows.NewCallback(ghostWndProc), Instance: moduleHandle(), ClassName: cls}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	h, _, _ := procCreateWindowExW.Call(wsExTopmost|wsExToolWindow|wsExLayered|wsExNoActivate|wsExTransparent,
		uintptr(unsafe.Pointer(cls)), 0, wsPopup, 0, 0, ghostW, ghostH, 0, 0, moduleHandle(), 0)
	if h == 0 {
		return
	}
	procSetLayeredWindowAttributes.Call(h, 0, 225, lwaAlpha) // slightly see-through
	ghostBrush, _, _ = procCreateSolidBr.Call(0x00F0E8E0)    // light grey-blue (BGR)
	ghostHwnd = h
}

func showGhost() {
	if ghostHwnd != 0 {
		procPostMessageW.Call(ghostHwnd, wmGhostShow, 0, 0)
	}
}

func hideGhost() {
	if ghostHwnd != 0 {
		procPostMessageW.Call(ghostHwnd, wmGhostHide, 0, 0)
	}
}

// setGhostItems labels the ghost from the dragged items' names.
func setGhostItems(names []string, firstIsDir bool) {
	if ghostHwnd == 0 || len(names) == 0 {
		return
	}
	label := names[0]
	if len(names) > 1 {
		label = fmt.Sprintf("%s + %d more", names[0], len(names)-1)
	}
	attrs := uintptr(fileAttrNormal)
	if firstIsDir {
		attrs = fileAttrDir
	}
	var sfi shFileInfo
	// SHGFI_USEFILEATTRIBUTES: the icon comes from the name's extension, so
	// the file need not exist here yet.
	procSHGetFileInfoW.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr(names[0]))), attrs,
		uintptr(unsafe.Pointer(&sfi)), unsafe.Sizeof(sfi), shgfiIcon|shgfiUseAttrs)
	ghostMu.Lock()
	ghostText = label
	old := ghostIcon
	ghostIcon = sfi.Icon
	ghostMu.Unlock()
	if old != 0 {
		procDestroyIcon.Call(old)
	}
	procPostMessageW.Call(ghostHwnd, wmGhostLabel, 0, 0)
}

// topNames lists the top-level names in a received file list.
func topNames(entries []bulkEntry) (names []string, firstIsDir bool) {
	seen := map[string]bool{}
	for _, e := range entries {
		top := strings.SplitN(e.name, "/", 2)[0]
		if !seen[top] {
			seen[top] = true
			if len(names) == 0 {
				firstIsDir = e.dir || strings.Contains(e.name, "/")
			}
			names = append(names, filepath.Base(top))
		}
	}
	return names, firstIsDir
}

func moveGhostToCursor(hwnd uintptr) {
	if p, ok := getCursorPos(); ok {
		procSetWindowPos.Call(hwnd, hwndTopmost, uintptr(p.X+14), uintptr(p.Y+20), ghostW, ghostH, swpNoActivate|swpShowWindow)
	}
}

func ghostWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmGhostShow:
		moveGhostToCursor(hwnd)
		procSetTimer.Call(hwnd, 1, 15, 0) // follow the pointer ~60 times a second
		return 0
	case wmGhostHide:
		procKillTimer.Call(hwnd, 1)
		procShowWindow.Call(hwnd, swHide)
		ghostMu.Lock()
		ghostText = "Files"
		ghostMu.Unlock()
		return 0
	case wmGhostLabel:
		procInvalidateRect.Call(hwnd, 0, 1)
		return 0
	case wmTimer:
		moveGhostToCursor(hwnd)
		return 0
	case wmPaint:
		var ps paintStruct
		hdc, _, _ := procBeginPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		r := rect{0, 0, ghostW, ghostH}
		procFillRect.Call(hdc, uintptr(unsafe.Pointer(&r)), ghostBrush)
		ghostMu.Lock()
		text, icon := ghostText, ghostIcon
		ghostMu.Unlock()
		if icon != 0 {
			procDrawIconEx.Call(hdc, (ghostW-32)/2, 4, icon, 32, 32, 0, 0, 3) // DI_NORMAL
		}
		font, _, _ := procGetStockObject.Call(defaultGUIFont)
		procSelectObject.Call(hdc, font)
		procSetBkMode.Call(hdc, 1) // TRANSPARENT
		procSetTextColor.Call(hdc, 0x00202020)
		tr := rect{6, 40, ghostW - 6, ghostH - 4}
		u := windows.StringToUTF16(text)
		procDrawTextW.Call(hdc, uintptr(unsafe.Pointer(&u[0])), uintptr(len(u)-1), uintptr(unsafe.Pointer(&tr)), dtCenter|dtSingleLine|dtEndEllipsis)
		procEndPaint.Call(hwnd, uintptr(unsafe.Pointer(&ps)))
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}
