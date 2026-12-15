package main

import (
	"encoding/binary"
	"fmt"
	"io"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// The user helper. On the receiving PC the agent runs as SYSTEM, and
// Windows will not let SYSTEM read what the signed-in user copies in File
// Explorer (it only sees an opaque "DataObject"). So while someone is signed
// in, the agent starts "cablemouse userhelper" as that user. The helper owns
// the clipboard exactly as the sender does on the other machine, and talks
// to the agent over a pair of private pipes the agent created for it. The
// agent relays clipboard messages between the helper and the partner.

// msgConn is a framed message connection: the encrypted network link, or
// the plain local pipe to the helper.
type msgConn interface {
	Read() ([]byte, error)
	Write([]byte) error
	Close() error
}

// pipeConn frames messages as uint32 length + bytes over a local pipe pair.
type pipeConn struct {
	r   io.ReadCloser
	w   io.WriteCloser
	wmu sync.Mutex
}

func (p *pipeConn) Read() ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(p.r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n == 0 || n > maxFrame {
		return nil, fmt.Errorf("bad frame length %d", n)
	}
	b := make([]byte, n)
	_, err := io.ReadFull(p.r, b)
	return b, err
}

func (p *pipeConn) Write(m []byte) error {
	p.wmu.Lock()
	defer p.wmu.Unlock()
	b := make([]byte, 4+len(m))
	binary.LittleEndian.PutUint32(b, uint32(len(m)))
	copy(b[4:], m)
	_, err := p.w.Write(b)
	return err
}

func (p *pipeConn) Close() error {
	p.r.Close()
	return p.w.Close()
}

// cmdUserHelper runs as the signed-in user, started by the agent.
func cmdUserHelper(args []string) error {
	dir := filepath.Join(os.Getenv("LOCALAPPDATA"), "cablemouse")
	logTo(filepath.Join(dir, "helper.log"), false)
	conn := &pipeConn{r: os.Stdin, w: os.Stdout}
	// Copy every log line to the agent too, so 'cablemouse status' shows it.
	log.SetOutput(io.MultiWriter(log.Writer(), helperLog{conn}))
	log.Printf("cablemouse %s user helper started", version)
	n := newNode(false, false, dir)
	n.recvDir = filepath.Join(dir, "clipboard")
	n.clip = startClipboard(n)
	n.runSession(conn, false)
	log.Printf("agent went away; exiting")
	return nil
}

type helperLog struct{ c *pipeConn }

func (h helperLog) Write(p []byte) (int, error) {
	_ = h.c.Write(append([]byte{msgLogLine}, p...))
	return len(p), nil
}

// ---- agent side ----

// isRelayed reports whether a message from the partner belongs to the
// helper rather than the agent.
func isRelayed(t byte) bool {
	return t == msgClipboard || t == msgBulkBegin || t == msgBulkData || t == msgBulkEnd
}

// relayToHelper passes a partner's clipboard message to the helper.
func (n *node) relayToHelper(m []byte) {
	n.helperMu.Lock()
	h := n.helper
	n.helperMu.Unlock()
	if h == nil {
		return // nobody signed in: nowhere to paste
	}
	_ = h.Write(m)
}

// superviseHelper keeps a user helper running for whoever is signed in at
// the console.
func (n *node) superviseHelper() {
	for {
		sid := windows.WTSGetActiveConsoleSessionId()
		proc, conn, err := startHelper(sid)
		if err != nil {
			time.Sleep(3 * time.Second) // usually: nobody signed in yet
			continue
		}
		log.Printf("user helper started in session %d", sid)
		n.helperMu.Lock()
		n.helper = conn
		n.helperMu.Unlock()
		n.serveHelper(conn)
		n.helperMu.Lock()
		n.helper = nil
		n.helperMu.Unlock()
		_ = windows.TerminateProcess(proc, 0)
		_ = windows.CloseHandle(proc)
		log.Printf("user helper stopped")
		time.Sleep(time.Second)
	}
}

// serveHelper reads what the helper sends until it goes away.
func (n *node) serveHelper(conn *pipeConn) {
	stop := make(chan struct{})
	defer close(stop)
	go func() { // the helper pings us; also ping it so it knows we are alive
		t := time.NewTicker(time.Second)
		defer t.Stop()
		for {
			select {
			case <-t.C:
				if conn.Write([]byte{msgPing}) != nil {
					return
				}
			case <-stop:
				return
			}
		}
	}()
	for {
		m, err := conn.Read()
		if err != nil {
			conn.Close()
			return
		}
		if !validMsg(m) {
			continue
		}
		switch m[0] {
		case msgPing:
			_ = conn.Write([]byte{msgPong})
		case msgClipWritten:
			n.clipWrittenAt.Store(time.Now().UnixNano())
		case msgLogLine:
			line := string(m[1:])
			if p := strings.SplitN(line, " ", 3); len(p) == 3 { // drop the helper's own date and time
				line = p[2]
			}
			log.Printf("helper: %s", strings.TrimSpace(line))
		case msgClipboard:
			if n.connected.Load() {
				n.emitWait(m)
			}
		case msgBulkBegin, msgBulkData, msgBulkEnd: // one queue, so they stay in order
			if n.connected.Load() {
				n.sendBulk(m)
			}
		}
	}
}

// startHelper launches "cablemouse.exe userhelper" as the user signed in to
// the given session, wired to two new pipes.
func startHelper(session uint32) (windows.Handle, *pipeConn, error) {
	var userTok windows.Token
	if err := windows.WTSQueryUserToken(session, &userTok); err != nil {
		return 0, nil, err
	}
	defer userTok.Close()
	exe, err := os.Executable()
	if err != nil {
		return 0, nil, err
	}
	sa := windows.SecurityAttributes{InheritHandle: 1}
	sa.Length = uint32(unsafe.Sizeof(sa))
	var childIn, parentOut, parentIn, childOut windows.Handle
	if err := windows.CreatePipe(&childIn, &parentOut, &sa, 0); err != nil {
		return 0, nil, err
	}
	if err := windows.CreatePipe(&parentIn, &childOut, &sa, 0); err != nil {
		windows.CloseHandle(childIn)
		windows.CloseHandle(parentOut)
		return 0, nil, err
	}
	// Only the child's ends may be inherited.
	_ = windows.SetHandleInformation(parentOut, windows.HANDLE_FLAG_INHERIT, 0)
	_ = windows.SetHandleInformation(parentIn, windows.HANDLE_FLAG_INHERIT, 0)

	var env *uint16
	if err := windows.CreateEnvironmentBlock(&env, userTok, false); err != nil {
		env = nil
	} else {
		defer windows.DestroyEnvironmentBlock(env)
	}
	si := windows.StartupInfo{
		Desktop:   windows.StringToUTF16Ptr(`winsta0\default`),
		Flags:     windows.STARTF_USESTDHANDLES,
		StdInput:  childIn,
		StdOutput: childOut,
	}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	flags := uint32(windows.CREATE_NO_WINDOW)
	if env != nil {
		flags |= windows.CREATE_UNICODE_ENVIRONMENT
	}
	cmd := windows.StringToUTF16Ptr(`"` + exe + `" userhelper`)
	err = windows.CreateProcessAsUser(userTok, nil, cmd, nil, nil, true, flags, env, nil, &si, &pi)
	windows.CloseHandle(childIn)
	windows.CloseHandle(childOut)
	if err != nil {
		windows.CloseHandle(parentOut)
		windows.CloseHandle(parentIn)
		return 0, nil, err
	}
	windows.CloseHandle(pi.Thread)
	conn := &pipeConn{r: os.NewFile(uintptr(parentIn), "helper-out"), w: os.NewFile(uintptr(parentOut), "helper-in")}
	return pi.Process, conn, nil
}
