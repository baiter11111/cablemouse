package main

import (
	"log"
	"runtime"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// injector owns one OS thread and plays the partner's input on this machine.
// On the receiving PC (follow = true) it first attaches the thread to the
// desktop that currently has input, so it also works on the sign-in screen,
// the lock screen and UAC prompts. That needs SYSTEM rights.
type injector struct {
	follow       bool // follow the input desktop (receiving PC, as SYSTEM)
	partnerRight bool // the partner machine sits to this machine's right
	jobs         chan func()
	desk         uintptr
	deskName     string
	lastSync     time.Time
	keys         map[uint32]keyInputRec // keys we pressed and have not released
	buttons      map[byte]bool
	// dragFromShell: the left button we are holding was pressed on File
	// Explorer or the desktop, so pushing across means dragging files.
	dragFromShell bool
	dragRoot      uintptr
	dragDesktop   bool
}

func newInjector(follow, partnerRight bool) *injector {
	inj := &injector{
		follow:       follow,
		partnerRight: partnerRight,
		jobs:         make(chan func(), 4096),
		keys:         map[uint32]keyInputRec{},
		buttons:      map[byte]bool{},
	}
	go func() {
		runtime.LockOSThread()
		for f := range inj.jobs {
			inj.syncDesktop(false)
			f()
		}
	}()
	return inj
}

func (inj *injector) do(f func()) {
	select {
	case inj.jobs <- f:
	default:
		log.Printf("injector queue full; dropping an event")
	}
}

func (inj *injector) syncDesktop(force bool) {
	if !inj.follow || (!force && time.Since(inj.lastSync) < 150*time.Millisecond) {
		return
	}
	inj.lastSync = time.Now()
	h, _, err := procOpenInputDesktop.Call(0, 0, genericAll)
	if h == 0 {
		log.Printf("OpenInputDesktop: %v", err)
		return
	}
	name := desktopName(h)
	if name == inj.deskName && inj.desk != 0 {
		procCloseDesktop.Call(h)
		return
	}
	if r, _, err := procSetThreadDesktop.Call(h); r == 0 {
		log.Printf("SetThreadDesktop(%s): %v", name, err)
		procCloseDesktop.Call(h)
		return
	}
	if inj.desk != 0 {
		procCloseDesktop.Call(inj.desk)
	}
	inj.desk, inj.deskName = h, name
	log.Printf("now on the %q desktop", name)
}

func desktopName(h uintptr) string {
	var buf [128]uint16
	var need uint32
	r, _, _ := procGetUserObjectInformationW.Call(h, uoiName, uintptr(unsafe.Pointer(&buf[0])), uintptr(len(buf)*2), uintptr(unsafe.Pointer(&need)))
	if r == 0 {
		return "?"
	}
	n := 0
	for n < len(buf) && buf[n] != 0 {
		n++
	}
	runes := make([]rune, n)
	for i := 0; i < n; i++ {
		runes[i] = rune(buf[i])
	}
	return string(runes)
}

func (inj *injector) mouse(in mouseInputRec) {
	if !sendMouseInput(in) {
		inj.syncDesktop(true)
		sendMouseInput(in)
	}
}

func (inj *injector) keyboard(in keyInputRec) {
	if !sendKeyInput(in) {
		inj.syncDesktop(true)
		sendKeyInput(in)
	}
}

func (inj *injector) moveTo(p point) {
	vs := virtualScreen()
	inj.mouse(mouseInputRec{
		Dx:    scale(p.X-vs.Left, max32(vs.Right-vs.Left-1, 1), 65535),
		Dy:    scale(p.Y-vs.Top, max32(vs.Bottom-vs.Top-1, 1), 65535),
		Flags: mouseeventfMove | mouseeventfAbsolute | mouseeventfVirtualDesk,
	})
}

// edgeMonitor is the monitor whose edge is shared with the partner.
func (inj *injector) edgeMonitor(int32) rect {
	return sharedEdgeMonitor(inj.partnerRight)
}

// enter puts the pointer on the edge facing the partner, y of the way down.
func (inj *injector) enter(y uint16) {
	vs := virtualScreen()
	mon := inj.edgeMonitor((vs.Top + vs.Bottom) / 2)
	py := mon.Top + scale(int32(y), 65535, max32(mon.Bottom-mon.Top-1, 1))
	// A couple of pixels in from the shared edge, so sliding along the edge
	// does not count as pushing back across it.
	px := mon.Left + 2
	if inj.partnerRight {
		px = mon.Right - 3
	}
	inj.moveTo(point{px, py})
}

// move moves the pointer by (dx, dy). If that pushes it off the edge facing
// the partner, it calls leave with the height instead (0..65535).
func (inj *injector) move(dx, dy int32, leave func(uint16)) {
	vs := virtualScreen()
	cur, ok := getCursorPos()
	if !ok {
		inj.syncDesktop(true)
		if cur, ok = getCursorPos(); !ok {
			cur = point{(vs.Left + vs.Right) / 2, (vs.Top + vs.Bottom) / 2}
		}
	}
	mon := monitorRectAt(cur)
	nx, ny := cur.X+dx, cur.Y+dy
	edge := sharedEdgeMonitor(inj.partnerRight)
	crossing := false
	if mon == edge {
		if inj.partnerRight {
			crossing = dx > 0 && nx >= mon.Right
		} else {
			crossing = dx < 0 && nx < mon.Left
		}
	}
	if crossing {
		// Buttons stay down: leave decides whether this is a file drag
		// (cancel it first) or not (just release them).
		y := clamp(ny, mon.Top, mon.Bottom-1) - mon.Top
		leave(uint16(scale(y, max32(mon.Bottom-mon.Top-1, 1), 65535)))
		return
	}
	inj.moveTo(point{clamp(nx, vs.Left, vs.Right-1), clamp(ny, vs.Top, vs.Bottom-1)})
}

var buttonFlags = map[byte][2]uint32{
	1: {mouseeventfLeftDown, mouseeventfLeftUp},
	2: {mouseeventfRightDown, mouseeventfRightUp},
	3: {mouseeventfMiddleDown, mouseeventfMiddleUp},
	4: {mouseeventfXDown, mouseeventfXUp},
	5: {mouseeventfXDown, mouseeventfXUp},
}

func (inj *injector) button(btn byte, down bool) {
	f, ok := buttonFlags[btn]
	if !ok {
		return
	}
	in := mouseInputRec{Flags: f[1]}
	if down {
		in.Flags = f[0]
		if btn == 1 {
			if cur, ok := getCursorPos(); ok {
				inj.dragRoot, inj.dragDesktop, inj.dragFromShell = shellRootAt(cur)
			}
		}
	}
	if btn >= 4 {
		in.MouseData = uint32(btn - 3) // XBUTTON1 or XBUTTON2
	}
	inj.mouse(in)
	if down {
		inj.buttons[btn] = true
	} else {
		delete(inj.buttons, btn)
	}
}

func (inj *injector) wheel(delta int16, horizontal bool) {
	in := mouseInputRec{Flags: mouseeventfWheel, MouseData: uint32(int32(delta))}
	if horizontal {
		in.Flags = mouseeventfHWheel
	}
	inj.mouse(in)
}

func (inj *injector) key(vk, scan uint16, fl byte) {
	in := keyInputRec{Vk: vk}
	if scan != 0 {
		in = keyInputRec{Scan: scan, Flags: keyeventfScanCode}
	}
	if fl&keyExtended != 0 {
		in.Flags |= keyeventfExtendedKey
	}
	id := uint32(vk)<<16 | uint32(scan)
	if fl&keyUp != 0 {
		in.Flags |= keyeventfKeyUp
		delete(inj.keys, id)
	} else {
		inj.keys[id] = in
	}
	inj.keyboard(in)
}

func (inj *injector) releaseButtons() {
	for b := range inj.buttons {
		inj.button(b, false)
	}
}

func (inj *injector) releaseAll() {
	inj.releaseButtons()
	for id, in := range inj.keys {
		in.Flags |= keyeventfKeyUp
		inj.keyboard(in)
		delete(inj.keys, id)
	}
}

// lock locks this machine, like Windows+L.
func (inj *injector) lock() {
	if r, _, err := procLockWorkStation.Call(); r == 0 {
		log.Printf("LockWorkStation: %v", err)
		return
	}
	log.Printf("locked")
}

// center puts the pointer in the middle of the monitor facing the partner.
func (inj *injector) center() {
	vs := virtualScreen()
	mon := inj.edgeMonitor((vs.Top + vs.Bottom) / 2)
	inj.moveTo(point{(mon.Left + mon.Right) / 2, (mon.Top + mon.Bottom) / 2})
}

// sas asks the cablemouse service to simulate Ctrl+Alt+Del. Windows ignores
// SendSAS unless the caller is a real service, and the agent is only a
// SYSTEM process started by it, so it signals the service instead.
func (inj *injector) sas() {
	if !inj.follow {
		return
	}
	h, err := windows.OpenEvent(windows.EVENT_MODIFY_STATE, false, windows.StringToUTF16Ptr(sasEventName))
	if err != nil {
		log.Printf("Ctrl+Alt+Del: cannot reach the service: %v", err)
		return
	}
	defer windows.CloseHandle(h)
	if err := windows.SetEvent(h); err != nil {
		log.Printf("Ctrl+Alt+Del: %v", err)
		return
	}
	log.Printf("asked the service for Ctrl+Alt+Del")
}
