package main

import (
	"errors"
	"log"
	"os"
	"path/filepath"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
)

// The service runs as LocalSystem in session 0, which has no screen and
// cannot inject input. Its only job is to keep one agent process running as
// SYSTEM in the session that owns the physical console, and to move it when
// that session changes (sign-in, sign-out, user switching).

func cmdService(args []string) error {
	isSvc, err := svc.IsWindowsService()
	if err != nil {
		return err
	}
	if !isSvc {
		return errors.New("'service' is started by Windows; use 'install' instead")
	}
	logTo(filepath.Join(agentDir(), "service.log"), false)
	return svc.Run(serviceName, &svcHandler{})
}

type svcHandler struct{}

type agentProc struct {
	h       windows.Handle
	pid     uint32
	session uint32
}

func (p *agentProc) alive() bool {
	ev, _ := windows.WaitForSingleObject(p.h, 0)
	return ev == 0x102 // WAIT_TIMEOUT: still running
}

func (p *agentProc) stop() {
	if p.alive() {
		_ = windows.TerminateProcess(p.h, 1)
		_, _ = windows.WaitForSingleObject(p.h, 3000)
	}
	_ = windows.CloseHandle(p.h)
}

func (h *svcHandler) Execute(args []string, r <-chan svc.ChangeRequest, s chan<- svc.Status) (bool, uint32) {
	s <- svc.Status{State: svc.StartPending}
	log.Printf("cablemouse %s service started", version)
	s <- svc.Status{State: svc.Running, Accepts: svc.AcceptStop | svc.AcceptShutdown | svc.AcceptSessionChange}

	// The agent sets this event to ask for Ctrl+Alt+Del, which Windows only
	// accepts from a service. Objects a LocalSystem service creates are
	// accessible only to SYSTEM and Administrators by default.
	if ev, err := windows.CreateEvent(nil, 0, 0, windows.StringToUTF16Ptr(sasEventName)); err != nil {
		log.Printf("Ctrl+Alt+Del event: %v", err)
	} else {
		go func() {
			for {
				if r, _ := windows.WaitForSingleObject(ev, windows.INFINITE); r != windows.WAIT_OBJECT_0 {
					return
				}
				if err := procSendSAS.Find(); err != nil {
					log.Printf("SendSAS unavailable: %v", err)
					continue
				}
				procSendSAS.Call(0)
				log.Printf("sent Ctrl+Alt+Del")
			}
		}()
	}

	var p *agentProc
	var lastStart time.Time
	check := func() {
		sid := windows.WTSGetActiveConsoleSessionId()
		if sid == 0xFFFFFFFF {
			return // between sessions
		}
		if p != nil {
			if p.alive() && p.session == sid {
				return
			}
			if p.alive() {
				log.Printf("console moved to session %d; restarting the agent", sid)
			} else {
				var code uint32
				_ = windows.GetExitCodeProcess(p.h, &code)
				log.Printf("agent exited with code %d", code)
			}
			p.stop()
			p = nil
		}
		if time.Since(lastStart) < 3*time.Second {
			return // don't spin if it keeps crashing
		}
		lastStart = time.Now()
		np, err := launchAgent(sid)
		if err != nil {
			log.Printf("could not start the agent in session %d: %v", sid, err)
			return
		}
		p = np
		log.Printf("agent started in session %d (pid %d)", sid, np.pid)
	}

	check()
	tick := time.NewTicker(2 * time.Second)
	defer tick.Stop()
	for {
		select {
		case c := <-r:
			switch c.Cmd {
			case svc.Interrogate:
				s <- c.CurrentStatus
			case svc.Stop, svc.Shutdown:
				s <- svc.Status{State: svc.StopPending}
				if p != nil {
					p.stop()
				}
				log.Printf("service stopped")
				return false, 0
			case svc.SessionChange:
				check()
			}
		case <-tick.C:
			check()
		}
	}
}

// launchAgent starts "cablemouse.exe agent" as SYSTEM in the given session,
// with no console window.
func launchAgent(session uint32) (*agentProc, error) {
	exe, err := os.Executable()
	if err != nil {
		return nil, err
	}
	var tok windows.Token
	if err := windows.OpenProcessToken(windows.CurrentProcess(), windows.TOKEN_ALL_ACCESS, &tok); err != nil {
		return nil, err
	}
	defer tok.Close()
	var dup windows.Token
	if err := windows.DuplicateTokenEx(tok, windows.MAXIMUM_ALLOWED, nil, windows.SecurityImpersonation, windows.TokenPrimary, &dup); err != nil {
		return nil, err
	}
	defer dup.Close()
	if err := windows.SetTokenInformation(dup, windows.TokenSessionId, (*byte)(unsafe.Pointer(&session)), 4); err != nil {
		return nil, err
	}
	si := windows.StartupInfo{Desktop: windows.StringToUTF16Ptr(`winsta0\default`)}
	si.Cb = uint32(unsafe.Sizeof(si))
	var pi windows.ProcessInformation
	cmdline := windows.StringToUTF16Ptr(`"` + exe + `" agent`)
	if err := windows.CreateProcessAsUser(dup, nil, cmdline, nil, nil, false, windows.CREATE_NO_WINDOW, nil, nil, &si, &pi); err != nil {
		return nil, err
	}
	_ = windows.CloseHandle(pi.Thread)
	return &agentProc{h: pi.Process, pid: pi.ProcessId, session: session}, nil
}
