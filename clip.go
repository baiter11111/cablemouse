package main

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"log"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

// clipSync keeps the clipboard the same on both machines: text, images
// (such as screenshots) and files copied in File Explorer. A hidden
// message-only window listens for clipboard changes. Text travels in one
// message; images and files are streamed in the background (see bulk.go).
// A signature of the last content seen stops the two machines echoing it
// back and forth.

const (
	cfDIB   = 8
	cfHDROP = 15

	clipText  byte = 0
	clipImage byte = 1
	clipFiles byte = 2
)

var (
	shell32                        = windows.NewLazySystemDLL("shell32.dll")
	procDragQueryFileW             = shell32.NewProc("DragQueryFileW")
	procIsClipboardFormatAvailable = user32.NewProc("IsClipboardFormatAvailable")
	procRegisterClipboardFormatW   = user32.NewProc("RegisterClipboardFormatW")
)

type clipContent struct {
	kind  byte
	text  string
	dib   []byte
	files []string
}

func (c clipContent) signature() [32]byte {
	h := sha256.New()
	h.Write([]byte{c.kind})
	switch c.kind {
	case clipText:
		h.Write([]byte(c.text))
	case clipImage:
		h.Write(c.dib)
	case clipFiles:
		h.Write([]byte(strings.Join(c.files, "\x00")))
	}
	var s [32]byte
	copy(s[:], h.Sum(nil))
	return s
}

type clipSync struct {
	n       *node
	hwnd    uintptr
	mu      sync.Mutex
	pending clipContent
	lastSig [32]byte // window thread only
	gen     uint64   // window thread only: counts clipboard changes
}

const wmClipRead = wmApp + 4

var activeClip *clipSync // the window procedure cannot carry a receiver

func startClipboard(n *node) *clipSync {
	c := &clipSync{n: n}
	activeClip = c
	ready := make(chan bool, 1)
	go c.loop(ready)
	select {
	case ok := <-ready:
		if !ok {
			return nil
		}
	case <-time.After(5 * time.Second):
		log.Printf("clipboard window did not start")
		return nil
	}
	return c
}

func (c *clipSync) loop(ready chan<- bool) {
	runtime.LockOSThread()
	cls := windows.StringToUTF16Ptr("cablemouse-clipboard")
	wc := wndClassEx{WndProc: windows.NewCallback(clipWndProc), Instance: moduleHandle(), ClassName: cls}
	wc.CbSize = uint32(unsafe.Sizeof(wc))
	procRegisterClassExW.Call(uintptr(unsafe.Pointer(&wc)))
	hwnd, _, err := procCreateWindowExW.Call(0, uintptr(unsafe.Pointer(cls)), uintptr(unsafe.Pointer(cls)), 0, 0, 0, 0, 0, hwndMessage, 0, moduleHandle(), 0)
	if hwnd == 0 {
		log.Printf("clipboard window: %v", err)
		ready <- false
		return
	}
	c.hwnd = hwnd
	if r, _, err := procAddClipboardFormatListener.Call(hwnd); r == 0 {
		log.Printf("clipboard listener: %v", err)
	} else {
		log.Printf("clipboard: watching for copies")
	}
	if cur, ok := readClipboard(hwnd); ok {
		c.lastSig = cur.signature() // don't send what was already there
	}
	ready <- true
	var m winMsg
	for {
		r, _, _ := procGetMessageW.Call(uintptr(unsafe.Pointer(&m)), 0, 0, 0)
		if int32(r) <= 0 {
			return
		}
		procTranslateMessage.Call(uintptr(unsafe.Pointer(&m)))
		procDispatchMessageW.Call(uintptr(unsafe.Pointer(&m)))
	}
}

func clipWndProc(hwnd, msg, wParam, lParam uintptr) uintptr {
	c := activeClip
	switch msg {
	case wmClipboardUpdate:
		// Let the program that copied finish with the clipboard first;
		// opening it straight away can make that program's copy fail.
		c.gen++
		gen := c.gen
		go func() {
			time.Sleep(150 * time.Millisecond)
			procPostMessageW.Call(hwnd, wmClipRead, uintptr(gen), 0)
		}()
		return 0
	case wmClipRead:
		if uint64(wParam) != c.gen {
			return 0 // another copy came along; read that one instead
		}
		cur, ok := readClipboard(hwnd)
		if !ok {
			log.Printf("clipboard: changed, but nothing I can send (formats: %s)", clipboardFormats(hwnd))
			return 0
		}
		log.Printf("clipboard: change noticed (%s)", cur.describe())
		c.n.localCopyAt.Store(time.Now().UnixNano())
		sig := cur.signature()
		if sig == c.lastSig && time.Now().UnixNano() > c.n.forceUntil.Load() {
			return 0 // unchanged, or what we just wrote ourselves
		}
		c.lastSig = sig
		if !c.n.connected.Load() {
			log.Printf("clipboard: copied here, but not connected")
			return 0
		}
		switch cur.kind {
		case clipText:
			if len(cur.text) > maxClipboardBytes {
				log.Printf("clipboard: copied %d characters here, too large to send", len(cur.text))
				return 0
			}
			log.Printf("clipboard: copied %d characters here; sending", len(cur.text))
			go c.n.emitWait(append([]byte{msgClipboard}, cur.text...))
		case clipImage:
			log.Printf("clipboard: copied an image here (%d KB); sending", len(cur.dib)>>10)
			go c.n.sendImage(cur.dib)
		case clipFiles:
			log.Printf("clipboard: copied %d file(s)/folder(s) here; sending", len(cur.files))
			go c.n.sendFiles(cur.files)
		}
		return 0
	case wmApp + 1:
		c.mu.Lock()
		p := c.pending
		c.mu.Unlock()
		c.lastSig = p.signature() // set first, so the update it causes is not sent back
		c.n.forceUntil.Store(0)
		if writeClipboard(hwnd, p) {
			c.n.clipWrittenAt.Store(time.Now().UnixNano())
			c.n.emit([]byte{msgClipWritten})
			log.Printf("clipboard: %s ready to paste", p.describe())
		} else {
			log.Printf("clipboard: could not write %s", p.describe())
		}
		return 0
	}
	r, _, _ := procDefWindowProcW.Call(hwnd, msg, wParam, lParam)
	return r
}

func (c clipContent) describe() string {
	switch c.kind {
	case clipImage:
		return "an image"
	case clipFiles:
		return "files"
	}
	return "text"
}

// set puts content from the partner on this machine's clipboard.
func (c *clipSync) set(p clipContent) {
	c.mu.Lock()
	c.pending = p
	c.mu.Unlock()
	procPostMessageW.Call(c.hwnd, wmApp+1, 0, 0)
}

func openClipboard(hwnd uintptr) bool {
	for i := 0; i < 10; i++ {
		if r, _, _ := procOpenClipboard.Call(hwnd); r != 0 {
			return true
		}
		time.Sleep(20 * time.Millisecond) // another program has it open
	}
	return false
}

func formatAvailable(f uintptr) bool {
	r, _, _ := procIsClipboardFormatAvailable.Call(f)
	return r != 0
}

// globalBytes copies the contents of a clipboard memory handle.
func globalBytes(h uintptr, limit int) []byte {
	p, _, _ := procGlobalLock.Call(h)
	if p == 0 {
		return nil
	}
	defer procGlobalUnlock.Call(h)
	size, _, _ := procGlobalSize.Call(h)
	n := int(size)
	if n > limit {
		return nil
	}
	return append([]byte(nil), unsafe.Slice((*byte)(unsafe.Pointer(p)), n)...)
}

// readClipboard reads what is on the clipboard, preferring files, then an
// image, then text.
func readClipboard(hwnd uintptr) (clipContent, bool) {
	if !openClipboard(hwnd) {
		return clipContent{}, false
	}
	defer procCloseClipboard.Call()
	if formatAvailable(cfHDROP) {
		if h, _, _ := procGetClipboardData.Call(cfHDROP); h != 0 {
			if files := dragQueryFiles(h); len(files) > 0 {
				return clipContent{kind: clipFiles, files: files}, true
			}
		}
	}
	// Fallback for a single file: Explorer also offers its path as "FileNameW".
	if f, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("FileNameW")))); f != 0 && formatAvailable(f) {
		if h, _, _ := procGetClipboardData.Call(f); h != 0 {
			if b := globalBytes(h, 64<<10); len(b) >= 2 {
				u := unsafe.Slice((*uint16)(unsafe.Pointer(&b[0])), len(b)/2)
				if p := windows.UTF16ToString(u); p != "" {
					return clipContent{kind: clipFiles, files: []string{p}}, true
				}
			}
		}
	}
	if formatAvailable(cfDIB) {
		if h, _, _ := procGetClipboardData.Call(cfDIB); h != 0 {
			if dib := globalBytes(h, maxImageBytes); len(dib) > 0 {
				return clipContent{kind: clipImage, dib: dib}, true
			}
		}
	}
	if formatAvailable(cfUnicodeText) {
		if h, _, _ := procGetClipboardData.Call(cfUnicodeText); h != 0 {
			b := globalBytes(h, 2*maxClipboardBytes+2)
			if len(b) >= 2 {
				u := unsafe.Slice((*uint16)(unsafe.Pointer(&b[0])), len(b)/2)
				end := 0
				for end < len(u) && u[end] != 0 {
					end++
				}
				if end > 0 {
					return clipContent{kind: clipText, text: string(utf16.Decode(u[:end]))}, true
				}
			}
		}
	}
	return clipContent{}, false
}

var (
	procEnumClipboardFormats    = user32.NewProc("EnumClipboardFormats")
	procGetClipboardFormatNameW = user32.NewProc("GetClipboardFormatNameW")
)

// clipboardFormats lists what is on the clipboard, for the log.
func clipboardFormats(hwnd uintptr) string {
	if !openClipboard(hwnd) {
		return "(clipboard busy)"
	}
	defer procCloseClipboard.Call()
	var names []string
	for f := uintptr(0); ; {
		f, _, _ = procEnumClipboardFormats.Call(f)
		if f == 0 || len(names) > 30 {
			break
		}
		var buf [128]uint16
		if n, _, _ := procGetClipboardFormatNameW.Call(f, uintptr(unsafe.Pointer(&buf[0])), 128); n > 0 {
			names = append(names, windows.UTF16ToString(buf[:n]))
		} else {
			names = append(names, fmt.Sprint(f))
		}
	}
	return strings.Join(names, ", ")
}

func dragQueryFiles(h uintptr) []string {
	count, _, _ := procDragQueryFileW.Call(h, 0xFFFFFFFF, 0, 0)
	var files []string
	for i := uintptr(0); i < count; i++ {
		n, _, _ := procDragQueryFileW.Call(h, i, 0, 0)
		if n == 0 {
			continue
		}
		buf := make([]uint16, n+1)
		procDragQueryFileW.Call(h, i, uintptr(unsafe.Pointer(&buf[0])), n+1)
		files = append(files, windows.UTF16ToString(buf))
	}
	return files
}

func utf16Bytes(s string) []byte {
	u := append(utf16.Encode([]rune(s)), 0)
	return unsafe.Slice((*byte)(unsafe.Pointer(&u[0])), len(u)*2)
}

// dropFiles builds a CF_HDROP block: a DROPFILES header followed by the
// paths as wide strings, each ending in NUL, with an extra NUL at the end.
func dropFiles(paths []string) []byte {
	b := make([]byte, 20)
	binary.LittleEndian.PutUint32(b[0:], 20) // pFiles: offset of the list
	binary.LittleEndian.PutUint32(b[16:], 1) // fWide: the paths are UTF-16
	for _, p := range paths {
		b = append(b, utf16Bytes(p)...)
	}
	return append(b, 0, 0)
}

func writeClipboard(hwnd uintptr, c clipContent) bool {
	type item struct {
		format uintptr
		data   []byte
	}
	var items []item
	switch c.kind {
	case clipText:
		items = []item{{cfUnicodeText, utf16Bytes(c.text)}}
	case clipImage:
		items = []item{{cfDIB, c.dib}}
	case clipFiles:
		items = []item{{cfHDROP, dropFiles(c.files)}}
		// Tell Explorer that pasting means "copy" rather than "move".
		if f, _, _ := procRegisterClipboardFormatW.Call(uintptr(unsafe.Pointer(windows.StringToUTF16Ptr("Preferred DropEffect")))); f != 0 {
			items = append(items, item{f, []byte{1, 0, 0, 0}}) // DROPEFFECT_COPY
		}
	}
	if !openClipboard(hwnd) {
		return false
	}
	defer procCloseClipboard.Call()
	procEmptyClipboard.Call()
	ok := true
	for _, it := range items {
		h, _, _ := procGlobalAlloc.Call(gmemMoveable, uintptr(len(it.data)))
		if h == 0 {
			ok = false
			continue
		}
		p, _, _ := procGlobalLock.Call(h)
		if p == 0 {
			procGlobalFree.Call(h)
			ok = false
			continue
		}
		copy(unsafe.Slice((*byte)(unsafe.Pointer(p)), len(it.data)), it.data)
		procGlobalUnlock.Call(h)
		if r, _, _ := procSetClipboardData.Call(it.format, h); r == 0 {
			procGlobalFree.Call(h) // ownership passes to Windows only on success
			ok = false
		}
	}
	return ok
}
