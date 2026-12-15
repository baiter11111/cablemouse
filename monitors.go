package main

import (
	"sync"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The shared edge. When several monitors line up on the side facing the
// partner (a laptop screen under an external monitor, say), only one of them
// is next to the partner's screen. cablemouse uses the top one: only its
// edge leads across, and the pointer always arrives back on it.

var (
	procEnumDisplayMonitors = user32.NewProc("EnumDisplayMonitors")

	monMu   sync.Mutex
	monList []rect
	monCB   = windows.NewCallback(func(hmon, hdc, lprc, data uintptr) uintptr {
		monList = append(monList, *(*rect)(unsafe.Pointer(lprc)))
		return 1
	})
)

func allMonitors() []rect {
	monMu.Lock()
	defer monMu.Unlock()
	monList = nil
	procEnumDisplayMonitors.Call(0, 0, monCB, 0)
	return append([]rect(nil), monList...)
}

// sharedEdgeMonitor is the top-most monitor on the side facing the partner.
func sharedEdgeMonitor(partnerRight bool) rect {
	vs := virtualScreen()
	best, found := rect{}, false
	for _, m := range allMonitors() {
		onEdge := (partnerRight && m.Right == vs.Right) || (!partnerRight && m.Left == vs.Left)
		if onEdge && (!found || m.Top < best.Top) {
			best, found = m, true
		}
	}
	if !found {
		return vs
	}
	return best
}

func (r rect) contains(p point) bool {
	return p.X >= r.Left && p.X < r.Right && p.Y >= r.Top && p.Y < r.Bottom
}
