package main

import (
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// A node is one machine's half of the link. Both machines run the same
// engine; they differ only in which side the partner sits on, and in whether
// the injector follows the secure desktops (the receiving PC does, as
// SYSTEM).
//
// There is one pointer, and it is on exactly one machine: the active one.
//
//   active here     this machine's own mouse and keyboard work normally, and
//                   input forwarded by the partner is played here too
//   active there    this machine's own mouse and keyboard are swallowed and
//                   forwarded to the partner; this machine's pointer is
//                   hidden and parked
//
// So every mouse and every keyboard always drives the screen the pointer is
// on. The pointer moves to the other machine when it is pushed off the edge
// facing it, by any mouse: the machine it leaves sends msgEnter and starts
// forwarding. Ctrl+Alt+Home (or Scroll Lock) on a forwarding machine pulls
// the pointer back to it (msgClaim). If the link drops, both machines become
// active on their own.

const (
	vkControl  = 0x11
	vkMenu     = 0x12
	vkEnd      = 0x23
	vkHome     = 0x24
	vkL        = 0x4C
	vkScroll   = 0x91
	vkLControl = 0xA2
	vkRControl = 0xA3
	vkLMenu    = 0xA4
	vkRMenu    = 0xA5
)

type node struct {
	partnerRight bool
	stateDir     string
	inj          *injector
	clip         *clipSync

	activeHere atomic.Bool // the pointer is on this machine
	connected  atomic.Bool
	lastHeard  atomic.Int64
	session    atomic.Int64 // which connection is current
	events     chan []byte  // input and small messages
	bulk       chan []byte  // images and files, sent only when no input waits
	bulkID     atomic.Uint32
	recvDir    string // where received files are put
	inMu       sync.Mutex
	relayClip  bool // agent: clipboard messages belong to the user helper
	helperMu   sync.Mutex
	helper     *pipeConn
	incoming   map[uint32]*incoming

	wantVisible atomic.Bool
	cursorKick  chan struct{}

	mu   sync.Mutex // guards park
	park point      // where our hidden pointer waits while forwarding

	ctrl, alt     bool    // hook thread only
	lbDown        bool    // hook thread only: this machine's left button is held
	dragFromShell bool    // hook thread only: ...and was pressed on Explorer or the desktop
	dragRoot      uintptr // hook thread only: that Explorer window
	dragDesktop   bool    // hook thread only: ...or it was the desktop

	dropPending   atomic.Bool  // a file drag arrived; the next left release drops it
	dropSince     atomic.Int64 // when that drag arrived
	clipWrittenAt atomic.Int64 // when the partner's clipboard content last landed here
	localCopyAt   atomic.Int64 // when something was last copied on this machine
	forceUntil    atomic.Int64 // until then, send a copy even if it looks unchanged (a drag)
}

// me is the node whose hooks are installed (hook callbacks cannot carry a
// receiver).
var me *node

func newNode(partnerRight, followDesktop bool, stateDir string) *node {
	n := &node{
		partnerRight: partnerRight,
		stateDir:     stateDir,
		inj:          newInjector(followDesktop, partnerRight),
		events:       make(chan []byte, 4096),
		bulk:         make(chan []byte, 8),
		incoming:     map[uint32]*incoming{},
		cursorKick:   make(chan struct{}, 1),
	}
	n.activeHere.Store(true)
	n.wantVisible.Store(true)
	// If we were stopped while the pointer was hidden, bring it back.
	if _, err := os.Stat(n.hiddenMarker()); err == nil {
		restoreSystemCursors()
		_ = os.Remove(n.hiddenMarker())
	} else {
		restoreIfBlank()
	}
	go n.cursorWorker()
	if followDesktop { // the receiving PC
		go n.pointerWatch()
	}
	me = n
	return n
}

func (n *node) hiddenMarker() string { return filepath.Join(n.stateDir, "cursor-hidden") }

// setCursorVisible asks for the pointer to be shown or hidden. One worker
// applies the latest request, so a quick hide-then-show can never end up
// applied in the wrong order.
func (n *node) setCursorVisible(v bool) {
	n.wantVisible.Store(v)
	select {
	case n.cursorKick <- struct{}{}:
	default:
	}
}

// pointerWatch makes sure Windows keeps drawing the pointer while it is on
// this machine: signing in, a desktop switch or a mouse being plugged in or
// out can each change whether it does.
//
// The number of mice is checked ten times a second, so an unplugged mouse is
// noticed at once. Windows stops drawing the pointer at some moment after
// the device disappears, so the refresh is repeated in a quick burst over
// the next few seconds: whenever Windows hides it, it is back within a
// fraction of a second.
func (n *node) pointerWatch() {
	const tick = 100 * time.Millisecond
	// When to refresh, counted from the moment the number of mice changed.
	burst := []time.Duration{0, 200, 400, 700, 1000, 1400, 2000, 2700, 3500, 4500, 6000}
	for i := range burst {
		burst[i] *= time.Millisecond
	}
	mice := mouseCount()
	var changedAt time.Time
	next := len(burst) // index into burst; len(burst): no burst running
	t := time.NewTicker(tick)
	defer t.Stop()
	for i := 0; ; i++ {
		<-t.C
		if now := mouseCount(); now != mice {
			mice, changedAt, next = now, time.Now(), 0
		}
		refresh := false
		for next < len(burst) && time.Since(changedAt) >= burst[next] {
			refresh = true
			next++
		}
		if !n.activeHere.Load() || !n.wantVisible.Load() {
			continue
		}
		if refresh {
			ensurePointerDrawn(true, "a mouse was plugged in or out")
		} else if i%10 == 0 {
			ensurePointerDrawn(false, "regular check")
		}
	}
}

func (n *node) cursorWorker() {
	visible := true
	for range n.cursorKick {
		want := n.wantVisible.Load()
		if want == visible {
			continue
		}
		if want {
			restoreSystemCursors()
			_ = os.Remove(n.hiddenMarker())
			if n.inj.follow { // the receiving PC
				time.Sleep(50 * time.Millisecond)
				ensurePointerDrawn(true, "the pointer arrived")
			}
		} else {
			_ = os.WriteFile(n.hiddenMarker(), nil, 0o600)
			if !hideSystemCursors() {
				log.Printf("could not hide the pointer")
			}
		}
		visible = want
	}
}

// emit queues a message for the partner without ever blocking (hook
// callbacks must return fast).
func (n *node) emit(m []byte) {
	select {
	case n.events <- m:
	default:
	}
}

// emitWait queues a message that must not be dropped, such as the clipboard.
func (n *node) emitWait(m []byte) {
	select {
	case n.events <- m:
	case <-time.After(2 * time.Second):
		log.Printf("link busy; dropped a %d-byte message", len(m))
	}
}

// ---- switching ----

// sendPointer hands the pointer to the partner, entering its screen at
// height y (0..65535). This machine starts forwarding its input.
func (n *node) sendPointer(y uint16, why string) {
	if !n.activeHere.CompareAndSwap(true, false) {
		return
	}
	n.dropPending.Store(false) // a carried drag went back: no drop here
	hideGhost()
	n.startForwarding()
	n.emit(encY(msgEnter, y))
	log.Printf("pointer -> other machine (%s)", why)
}

// startForwarding hides and parks this machine's pointer in the middle of
// its screen nearest the partner, away from the shared edge.
func (n *node) startForwarding() {
	mon := sharedEdgeMonitor(n.partnerRight)
	park := point{(mon.Left + mon.Right) / 2, (mon.Top + mon.Bottom) / 2}
	n.mu.Lock()
	n.park = park
	n.mu.Unlock()
	setCursorPos(park)
	showCatcher(park)
	n.setCursorVisible(false)
	n.inj.do(func() { n.inj.releaseAll() }) // nothing the partner pressed stays down here
}

// takePointer makes this machine active. If enterY >= 0 the pointer appears
// on the edge facing the partner at that height; otherwise it appears in the
// middle of the screen.
func (n *node) takePointer(enterY int32, why string) {
	if n.activeHere.Swap(true) {
		return
	}
	hideCatcher()
	if enterY < 0 {
		n.inj.do(func() { n.inj.center() })
	} else {
		y := uint16(enterY)
		n.inj.do(func() { n.inj.enter(y) })
	}
	n.setCursorVisible(true)
	log.Printf("pointer -> this machine (%s)", why)
}

// atEdge reports whether a physical move to p, from cur, pushes against the
// edge facing the partner, and the height (0..65535) along that edge.
func (n *node) atEdge(p, cur point) (uint16, bool) {
	vs := virtualScreen() // cheap test first: this runs on every mouse move
	if (n.partnerRight && p.X < vs.Right-1) || (!n.partnerRight && p.X > vs.Left) {
		return 0, false
	}
	mon := sharedEdgeMonitor(n.partnerRight)
	if !mon.contains(cur) {
		return 0, false // only the shared edge's monitor leads across
	}
	stuck := p.X == cur.X && p.Y == cur.Y // the system clamped a push into the edge
	var pushing bool
	if n.partnerRight {
		pushing = p.X >= mon.Right-1 && (p.X > cur.X || stuck)
	} else {
		pushing = p.X <= mon.Left && (p.X < cur.X || stuck)
	}
	if !pushing || p.Y < mon.Top || p.Y >= mon.Bottom {
		return 0, false
	}
	h := max32(mon.Bottom-mon.Top-1, 1)
	return uint16(scale(clamp(p.Y-mon.Top, 0, h), h, 65535)), true
}

// ---- capture: low-level hooks on this machine's own mouse and keyboard ----

func (n *node) hookLoop() error {
	runtime.LockOSThread()
	mouseCB := windows.NewCallback(mouseHook)
	keyCB := windows.NewCallback(keyHook)
	hmod := moduleHandle()
	if h, _, err := procSetWindowsHookExW.Call(whMouseLL, mouseCB, hmod, 0); h == 0 {
		return fmt.Errorf("mouse hook: %v", err)
	}
	if h, _, err := procSetWindowsHookExW.Call(whKeyboardLL, keyCB, hmod, 0); h == 0 {
		return fmt.Errorf("keyboard hook: %v", err)
	}
	makeCatcher()
	makeGhost()
	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return nil
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func passOn(nCode, wParam, lParam uintptr) uintptr {
	r, _, _ := procCallNextHookEx.Call(0, nCode, wParam, lParam)
	return r
}

func mouseHook(nCode, wParam, lParam uintptr) uintptr {
	if int32(nCode) < 0 {
		return passOn(nCode, wParam, lParam)
	}
	ms := (*msllHook)(unsafe.Pointer(lParam))
	if ms.Flags&llmhfInjected != 0 {
		return passOn(nCode, wParam, lParam)
	}
	n := me
	switch wParam {
	case wmLButtonDown:
		n.lbDown = true
		n.dragRoot, n.dragDesktop, n.dragFromShell = shellRootAt(ms.Pt)
	case wmLButtonUp:
		n.lbDown = false
	}
	if n.activeHere.Load() {
		if wParam == wmLButtonUp && n.dropPending.Swap(false) {
			go n.finishDrop(n.dropSince.Load()) // let go after a drag arrived: drop here
			return 1
		}
		if wParam == wmMouseMove && n.connected.Load() {
			if cur, ok := getCursorPos(); ok {
				if y, ok := n.atEdge(ms.Pt, cur); ok {
					if n.lbDown && n.dragFromShell {
						n.sendPointerDragging(y, n.dragRoot, n.dragDesktop)
					} else {
						n.sendPointer(y, "pushed by this machine's mouse")
					}
					return 1
				}
			}
		}
		return passOn(nCode, wParam, lParam)
	}

	// The pointer is on the partner: forward everything, swallow it here.
	switch wParam {
	case wmMouseMove:
		n.mu.Lock()
		park := n.park
		n.mu.Unlock()
		if dx, dy := ms.Pt.X-park.X, ms.Pt.Y-park.Y; dx != 0 || dy != 0 {
			n.emit(encMove(dx, dy))
		}
	case wmLButtonDown:
		n.emit(encButton(1, true))
	case wmLButtonUp:
		n.emit(encButton(1, false))
	case wmRButtonDown:
		n.emit(encButton(2, true))
	case wmRButtonUp:
		n.emit(encButton(2, false))
	case wmMButtonDown:
		n.emit(encButton(3, true))
	case wmMButtonUp:
		n.emit(encButton(3, false))
	case wmXButtonDown, wmXButtonUp:
		btn := byte(3 + (ms.MouseData>>16)&0xFFFF) // XBUTTON1 -> 4, XBUTTON2 -> 5
		n.emit(encButton(btn, wParam == wmXButtonDown))
	case wmMouseWheel:
		n.emit(encWheel(int16(ms.MouseData>>16), false))
	case wmMouseHWheel:
		n.emit(encWheel(int16(ms.MouseData>>16), true))
	}
	return 1
}

func keyHook(nCode, wParam, lParam uintptr) uintptr {
	if int32(nCode) < 0 {
		return passOn(nCode, wParam, lParam)
	}
	kb := (*kbdllHook)(unsafe.Pointer(lParam))
	if kb.Flags&llkhfInjected != 0 {
		return passOn(nCode, wParam, lParam)
	}
	n := me
	up := kb.Flags&llkhfUp != 0
	switch kb.VkCode {
	case vkControl, vkLControl, vkRControl:
		n.ctrl = !up
	case vkMenu, vkLMenu, vkRMenu:
		n.alt = !up
	}
	if n.activeHere.Load() {
		return passOn(nCode, wParam, lParam)
	}
	switch {
	case kb.VkCode == vkScroll, kb.VkCode == vkHome && n.ctrl && n.alt:
		if !up {
			n.emit([]byte{msgClaim})
			n.takePointer(-1, "taken back with the keyboard shortcut")
		}
		return 1
	case kb.VkCode == vkEnd && n.ctrl && n.alt:
		if !up {
			n.emit([]byte{msgSAS})
		}
		return 1
	case kb.VkCode == vkL && n.ctrl && n.alt:
		// Windows+L is handled by this machine's Windows before any hook
		// sees it, so locking the other machine has its own shortcut.
		if !up {
			n.emit([]byte{msgLock})
		}
		return 1
	}
	var flags byte
	if kb.Flags&llkhfExtended != 0 {
		flags |= keyExtended
	}
	if up {
		flags |= keyUp
	}
	n.emit(encKey(uint16(kb.VkCode), uint16(kb.ScanCode), flags))
	return 1
}

// ---- messages from the partner ----

func (n *node) handle(m []byte) {
	if n.relayClip && isRelayed(m[0]) {
		if m[0] == msgBulkBegin && n.dropPending.Load() {
			if _, _, entries, err := decBulkBegin(m); err == nil {
				setGhostItems(topNames(entries))
			}
		}
		n.relayToHelper(m)
		return
	}
	switch m[0] {
	case msgEnter:
		n.dropPending.Store(false)
		hideGhost()
		n.takePointer(int32(decY(m)), "the other machine handed it over")
	case msgEnterDrag:
		n.dropSince.Store(time.Now().UnixNano())
		n.dropPending.Store(true)
		showGhost()
		n.takePointer(int32(decY(m)), "the other machine handed it over, dragging files")
	case msgDragFrom: // user helper: the agent saw a drag leave; send its files
		hwnd := uintptr(binary.LittleEndian.Uint64(m[1:]))
		go n.sendDraggedFiles(hwnd, m[9] == 1)
	case msgClaim:
		if n.activeHere.CompareAndSwap(true, false) {
			n.startForwarding()
			log.Printf("pointer -> other machine (it took it back)")
		}
	case msgClipboard:
		if n.clip != nil {
			n.clip.set(clipContent{kind: clipText, text: string(m[1:])})
		} else {
			log.Printf("clipboard: received text, but the clipboard watcher is not running")
		}
	case msgBulkBegin, msgBulkData, msgBulkEnd:
		n.inMu.Lock()
		n.handleBulk(m)
		n.inMu.Unlock()
	case msgSAS:
		n.inj.do(func() { n.inj.sas() })
	case msgLock:
		n.inj.do(func() { n.inj.lock() })
	case msgMove, msgButton, msgWheel, msgKey:
		if n.activeHere.Load() {
			n.playInput(m)
		}
	}
}

func (n *node) playInput(m []byte) {
	switch m[0] {
	case msgMove:
		dx := int32(leU32(m[1:]))
		dy := int32(leU32(m[5:]))
		n.inj.do(func() { n.inj.move(dx, dy, n.pushedAcross) })
	case msgButton:
		btn, down := m[1], m[2] == 1
		if btn == 1 && !down && n.dropPending.Swap(false) {
			go n.finishDrop(n.dropSince.Load()) // let go after a drag: drop the files here
			return
		}
		n.inj.do(func() { n.inj.button(btn, down) })
	case msgWheel:
		d := int16(uint16(m[1]) | uint16(m[2])<<8)
		h := m[3] == 1
		n.inj.do(func() { n.inj.wheel(d, h) })
	case msgKey:
		vk := uint16(m[1]) | uint16(m[2])<<8
		scan := uint16(m[3]) | uint16(m[4])<<8
		fl := m[5]
		n.inj.do(func() { n.inj.key(vk, scan, fl) })
	}
}

// pushedAcross runs on the injector thread when the partner's mouse pushes
// our pointer off the edge facing it: the pointer goes back over there.
func (n *node) pushedAcross(y uint16) {
	if n.inj.buttons[1] && n.inj.dragFromShell {
		n.sendPointerDragging(y, n.inj.dragRoot, n.inj.dragDesktop)
		return
	}
	n.inj.releaseButtons()
	n.sendPointer(y, "pushed by the other machine's mouse")
}

// ---- the long-lived input connection ----

// runSession carries input both ways over one connection until it drops.
// claim: this side starts with the pointer (the sender does).
func (n *node) runSession(sc msgConn, claim bool) {
	id := n.session.Add(1)
	for len(n.events) > 0 {
		<-n.events
	}
	for len(n.bulk) > 0 {
		<-n.bulk
	}
	n.inMu.Lock()
	n.dropIncoming()
	n.inMu.Unlock()
	n.lastHeard.Store(time.Now().UnixNano())
	n.connected.Store(true)
	if claim {
		n.takePointer(-1, "connected")
		n.emit([]byte{msgClaim})
	}

	done := make(chan struct{})
	go func() {
		defer close(done)
		for {
			m, err := sc.Read()
			if err != nil {
				return
			}
			n.lastHeard.Store(time.Now().UnixNano())
			if !validMsg(m) {
				continue
			}
			if m[0] == msgPing {
				_ = sc.Write([]byte{msgPong})
				continue
			}
			n.handle(m)
		}
	}()

	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	write := func(m []byte) bool { return sc.Write(m) == nil }
loop:
	for {
		// Input first: only when no mouse or key event is waiting does a
		// piece of a copied image or file go out.
		select {
		case m := <-n.events:
			if !n.writeEvent(m, write) {
				break loop
			}
			continue
		default:
		}
		select {
		case b := <-n.bulk:
			if !write(b) {
				break loop
			}
		case m := <-n.events:
			if !n.writeEvent(m, write) {
				break loop
			}
		case <-tick.C:
			// Safety: if the partner goes quiet, never leave this machine's
			// mouse and keyboard swallowed.
			if time.Since(time.Unix(0, n.lastHeard.Load())) > 3*time.Second {
				log.Printf("the other machine stopped answering")
				break loop
			}
			if !write([]byte{msgPing}) {
				break loop
			}
		case <-done:
			break loop
		}
	}
	sc.Close()
	<-done
	if n.session.Load() != id {
		return // a newer connection has already taken over
	}
	n.connected.Store(false)
	n.takePointer(-1, "link lost")
	n.inj.do(func() { n.inj.releaseAll() })
}

// writeEvent sends one queued event, merging a burst of moves into one.
func (n *node) writeEvent(m []byte, write func([]byte) bool) bool {
	if m[0] != msgMove {
		return write(m)
	}
	mv, next := n.coalesceMoves(m)
	return write(mv) && (next == nil || write(next))
}

// coalesceMoves merges moves that are already queued into one message, so a
// fast mouse does not flood the link. If it pulls a non-move event off the
// queue it returns it as next, to be sent straight after.
func (n *node) coalesceMoves(first []byte) (move, next []byte) {
	dx := int32(leU32(first[1:]))
	dy := int32(leU32(first[5:]))
	for i := 0; i < 64; i++ {
		select {
		case m := <-n.events:
			if m[0] != msgMove {
				return encMove(dx, dy), m
			}
			dx += int32(leU32(m[1:]))
			dy += int32(leU32(m[5:]))
		default:
			return encMove(dx, dy), nil
		}
	}
	return encMove(dx, dy), nil
}

func leU32(b []byte) uint32 {
	return uint32(b[0]) | uint32(b[1])<<8 | uint32(b[2])<<16 | uint32(b[3])<<24
}

func max32(a, b int32) int32 {
	if a > b {
		return a
	}
	return b
}
