package main

import (
	"errors"
	"fmt"
	"log"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"time"

	"golang.org/x/sys/windows"
)

// The sender is the machine on the left: it connects to the receiving PC on
// its right and keeps that connection up. Control works both ways once
// connected.

func cmdSend(args []string) error {
	cfg, key, err := loadSenderConfig()
	if err != nil {
		return err
	}
	if _, err := windows.CreateMutex(nil, false, windows.StringToUTF16Ptr(`Local\cablemouse-sender`)); err != nil {
		if errors.Is(err, windows.ERROR_ALREADY_EXISTS) {
			return errors.New("the sender is already running")
		}
	}
	logTo(filepath.Join(senderDir(), "sender.log"), true)
	setDPIAware()
	log.Printf("cablemouse %s: PC at %s. Push the pointer off the right edge to use the PC. Ctrl+Alt+Home brings it back; Ctrl+Alt+End sends Ctrl+Alt+Del.", version, cfg.Server)

	n := newNode(true, false, senderDir())
	n.recvDir = filepath.Join(os.Getenv("LOCALAPPDATA"), "cablemouse", "clipboard")
	n.clip = startClipboard(n)

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, os.Interrupt)
	go func() {
		<-stop
		restoreSystemCursors()
		_ = os.Remove(n.hiddenMarker())
		os.Exit(0)
	}()

	go func() {
		wasUp := false
		for {
			sc, err := dialPC(cfg.Server, key)
			if err == nil {
				err = sc.Write([]byte{msgSession})
			}
			if err != nil {
				if wasUp {
					log.Printf("lost the PC: %v", err)
				}
				wasUp = false
				time.Sleep(2 * time.Second)
				continue
			}
			log.Printf("connected to the PC at %s", cfg.Server)
			wasUp = true
			n.runSession(sc, true)
			log.Printf("disconnected from the PC")
			time.Sleep(time.Second)
		}
	}()
	return n.hookLoop()
}

func dialPC(server string, key []byte) (*secureConn, error) {
	c, err := net.DialTimeout("tcp", server, 3*time.Second)
	if err != nil {
		return nil, err
	}
	if tc, ok := c.(*net.TCPConn); ok {
		_ = tc.SetNoDelay(true)
	}
	sc, err := clientHandshake(c, key)
	if err != nil {
		c.Close()
		return nil, err
	}
	return sc, nil
}

// cmdStatus asks the PC for the tail of its logs.
func cmdStatus(args []string) error {
	cfg, key, err := loadSenderConfig()
	if err != nil {
		return err
	}
	sc, err := dialPC(cfg.Server, key)
	if err != nil {
		return fmt.Errorf("cannot reach the PC at %s: %w", cfg.Server, err)
	}
	defer sc.Close()
	if err := sc.Write([]byte{msgStatus}); err != nil {
		return err
	}
	_ = sc.c.SetReadDeadline(time.Now().Add(10 * time.Second))
	for {
		m, err := sc.Read()
		if err != nil {
			return err
		}
		if m[0] == msgStatusReply {
			fmt.Fprintf(os.Stdout, "Connected to %s and the key matches.\n\n%s", cfg.Server, m[1:])
			return nil
		}
	}
}
