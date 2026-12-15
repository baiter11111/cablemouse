package main

import (
	"log"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Precision touchpads deliver two-finger scrolling straight to the window
// under the pointer, without passing through the low-level mouse hook. So
// while this machine controls the partner, a small, almost invisible,
// always-on-top window sits under the parked pointer. The touchpad's scroll
// messages land in it and are forwarded like wheel events. (A real mouse
// wheel is caught by the hook first and never reaches it.)

var (
	procSetLayeredWindowAttributes = user32.NewProc("SetLayeredWindowAttributes")
	procSetWindowPos               = user32.NewProc("SetWindowPos")
	procShowWindow                 = user32.NewProc("ShowWindow")
	procLockWorkStation            = user32.NewProc("LockWorkStation")
)

const (
	wsPopup          = 0x80000000
	wsExTopmost      = 0x00000008
	wsExToolWindow   = 0x00000080
	wsExLayered      = 0x00080000
	wsExNoActivate   = 0x08000000
	lwaAlpha         = 0x2
	swHide           = 0
	swpNoActivate    = 0x0010
	swpShowWindow    = 0x0040
	hwndTopmost      = ^uintptr(0) // (HWND)-1
	wmCatcherShow    = wmApp + 2
	wmCatcherHide    = wmApp + 3
	catcherHalfWidth = 150
)

var catcherHwnd uintptr

// makeCatcher creates the window on the calling thread, which must run a
// message loop (the hook thread does).
func makeCatcher() {
	cls := windows.StringToUTF16Ptr("cablemouse-catcher")
	wc := wndClassEx{WndProc: windows.NewCallback(catcherWndProc), Instance: moduleHandle(), ClassName: cls}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	h, _, err := procCreateWindowExW.Call(wsExTopmost|wsExToolWindow|wsExLayered|wsExNoActivate,
		uintptr(unsafe.Pointer(cls)), 0, wsPopup, 0, 0, 1, 1, 0, 0, moduleHandle(), 0)
	if h == 0 {
		log.Printf("scroll catcher: %v", err)
		return
	}
	// Alpha 1 of 255: invisible to the eye, but still hit-tested, so the
	// touchpad's scrolling is sent to it.
	procSetLayeredWindowAttributes.Call(h, 0, 1, lwaAlpha)
	catcherHwnd = h
}

func showCatcher(at point) {
	if catcherHwnd != 0 {
		procPostMessageW.Call(catcherHwnd, wmCatcherShow, uintptr(uint32(at.X)), uintptr(uint32(at.Y)))
	}
}

func hideCatcher() {
	if catcherHwnd != 0 {
		procPostMessageW.Call(catcherHwnd, wmCatcherHide, 0, 0)
	}
}

func catcherWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	switch msg {
	case wmCatcherShow:
		x, y := int32(uint32(wParam)), int32(uint32(lParam))
		procSetWindowPos.Call(hwnd, hwndTopmost, uintptr(x-catcherHalfWidth), uintptr(y-catcherHalfWidth),
			2*catcherHalfWidth, 2*catcherHalfWidth, swpNoActivate|swpShowWindow)
		return 0
	case wmCatcherHide:
		procShowWindow.Call(hwnd, swHide)
		return 0
	case wmMouseWheel, wmMouseHWheel:
		if n := me; n != nil && !n.activeHere.Load() {
			n.emit(encWheel(int16(uint16(wParam>>16)), msg == wmMouseHWheel))
		}
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}
