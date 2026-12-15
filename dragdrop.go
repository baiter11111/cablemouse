package main

import (
	"context"
	"encoding/binary"
	"fmt"
	"log"
	"os"
	"os/exec"
	"strings"
	"syscall"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// Drag and drop between the machines, for files dragged in File Explorer or
// on the desktop.
//
// A real drag cannot cross from one Windows to another, so cablemouse turns
// it into a file transfer:
//  1. A drag that started on an Explorer window or the desktop reaches the
//     shared edge. The pointer crosses with msgEnterDrag, and the drag is
//     cancelled on the machine it left (Esc, then the button is released).
//  2. That machine asks the Explorer window the drag started in which files
//     are selected, and sends them. (For the desktop, which cannot be asked,
//     it presses Ctrl+C and the clipboard sync sends them.) On the PC this
//     happens in the user helper, which runs as the signed-in user.
//  3. On the other machine, letting go of the button clicks where you let go
//     and, once the files have arrived, pastes them there (Ctrl+V).

var (
	procWindowFromPoint = user32.NewProc("WindowFromPoint")
	procGetAncestor     = user32.NewProc("GetAncestor")
	procGetClassNameW   = user32.NewProc("GetClassNameW")
)

const (
	vkEscape = 0x1B
	vkC      = 0x43
	vkV      = 0x56
	gaRoot   = 2
)

// shellRootAt returns the top-level window at p if it is File Explorer or
// the desktop.
func shellRootAt(p point) (hwnd uintptr, desktop, ok bool) {
	packed := uintptr(uint32(p.X)) | uintptr(uint32(p.Y))<<32
	h, _, _ := procWindowFromPoint.Call(packed)
	if h == 0 {
		return 0, false, false
	}
	root, _, _ := procGetAncestor.Call(h, gaRoot)
	if root == 0 {
		root = h
	}
	var buf [64]uint16
	n, _, _ := procGetClassNameW.Call(root, uintptr(unsafe.Pointer(&buf[0])), 64)
	switch windows.UTF16ToString(buf[:n]) {
	case "CabinetWClass", "ExploreWClass":
		return root, false, true
	case "Progman", "WorkerW":
		return root, true, true
	}
	return 0, false, false
}

func tapKey(vk uint16, down bool) {
	in := keyInputRec{Vk: vk}
	if !down {
		in.Flags = keyeventfKeyUp
	}
	sendKeyInput(in)
}

func chord(mod, key uint16) {
	tapKey(mod, true)
	tapKey(key, true)
	tapKey(key, false)
	tapKey(mod, false)
}

func slowChord(mod, key uint16) {
	tapKey(mod, true)
	time.Sleep(40 * time.Millisecond)
	tapKey(key, true)
	time.Sleep(40 * time.Millisecond)
	tapKey(key, false)
	time.Sleep(40 * time.Millisecond)
	tapKey(mod, false)
}

// sendPointerDragging hands the pointer over in the middle of a file drag
// that started in the given Explorer window (or on the desktop).
func (n *node) sendPointerDragging(y uint16, from uintptr, desktop bool) {
	if !n.activeHere.CompareAndSwap(true, false) {
		return
	}
	// Queued before startForwarding's release of held buttons, so the drag
	// is cancelled before the button goes up: otherwise the files would be
	// dropped at the edge of this screen. At human speed, because Explorer's
	// drag loop checks the keyboard on a timer.
	n.inj.do(func() {
		tapKey(vkEscape, true)
		time.Sleep(80 * time.Millisecond)
		tapKey(vkEscape, false)
		time.Sleep(150 * time.Millisecond)
		sendMouseInput(mouseInputRec{Flags: mouseeventfLeftUp}) // the real release goes across
		delete(n.inj.buttons, 1)
	})
	n.startForwarding()
	n.emit(encY(msgEnterDrag, y))
	log.Printf("pointer -> other machine, dragging files")

	if n.relayClip {
		// On the PC, SYSTEM cannot see the user's files: the helper does it.
		n.relayToHelper(encDragFrom(from, desktop))
		return
	}
	go n.sendDraggedFiles(from, desktop)
}

func encDragFrom(hwnd uintptr, desktop bool) []byte {
	b := make([]byte, 10)
	b[0] = msgDragFrom
	binary.LittleEndian.PutUint64(b[1:], uint64(hwnd))
	if desktop {
		b[9] = 1
	}
	return b
}

// sendDraggedFiles sends what was being dragged (runs as the user).
func (n *node) sendDraggedFiles(from uintptr, desktop bool) {
	time.Sleep(300 * time.Millisecond) // let the cancelled drag settle
	if paths := explorerSelection(from, desktop); len(paths) > 0 {
		log.Printf("drag: sending %d selected item(s)", len(paths))
		n.sendFiles(paths)
		return
	}
	log.Printf("drag: Explorer did not report a selection; trying Ctrl+C")
	n.forceUntil.Store(time.Now().Add(3 * time.Second).UnixNano())
	n.inj.do(func() { slowChord(vkControl, vkC) })
}

// explorerSelection asks the File Explorer window hwnd (or the desktop)
// which items are selected, through Windows' Shell automation.
func explorerSelection(hwnd uintptr, desktop bool) []string {
	script := fmt.Sprintf(`$h=%d; foreach($w in (New-Object -ComObject Shell.Application).Windows()){ if([int64]$w.HWND -eq $h){ foreach($i in $w.Document.SelectedItems()){ $i.Path } } }`, hwnd)
	if desktop {
		// The desktop is not in the Windows() list; FindWindowSW with
		// SWC_DESKTOP (8) and SWFO_NEEDDISPATCH (1) finds it.
		script = `$sw=(New-Object -ComObject Shell.Application).Windows(); $h=0; $d=$sw.FindWindowSW(0,$null,8,[ref]$h,1); foreach($i in $d.Document.SelectedItems()){ $i.Path }`
	}
	ctx, cancel := context.WithTimeout(context.Background(), 8*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "powershell.exe", "-NoProfile", "-NonInteractive", "-STA", "-Command", script)
	cmd.SysProcAttr = &syscall.SysProcAttr{HideWindow: true, CreationFlags: windows.CREATE_NO_WINDOW}
	out, err := cmd.Output()
	if err != nil {
		log.Printf("drag: asking Explorer failed: %v", err)
		return nil
	}
	var paths []string
	for _, line := range strings.Split(string(out), "\n") {
		p := strings.TrimSpace(line)
		if p == "" {
			continue
		}
		if _, err := os.Stat(p); err == nil {
			paths = append(paths, p)
		}
	}
	return paths
}

// finishDrop runs when the button is let go on this machine after a drag
// arrived from the other one.
func (n *node) finishDrop(since int64) {
	hideGhost()
	at, _ := getCursorPos()
	deadline := time.Now().Add(2 * time.Minute)
	for n.clipWrittenAt.Load() <= since {
		if time.Now().After(deadline) {
			log.Printf("drop: the dragged files never arrived")
			return
		}
		time.Sleep(100 * time.Millisecond)
	}
	if !n.activeHere.Load() {
		log.Printf("drop: files arrived after the pointer moved away; paste them with Ctrl+V")
		return
	}
	n.inj.do(func() {
		n.inj.moveTo(at)
		n.inj.mouse(mouseInputRec{Flags: mouseeventfLeftDown})
		n.inj.mouse(mouseInputRec{Flags: mouseeventfLeftUp})
		time.Sleep(150 * time.Millisecond)
		chord(vkControl, vkV)
	})
	log.Printf("drop: pasted the dragged files")
}
