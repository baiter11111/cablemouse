package main

import (
	"fmt"
	"log"
	"net"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// The agent runs on the receiving PC as SYSTEM, in the session that owns the
// physical screen (the service starts it there). It is the PC's node: it
// plays the sender's input, including on the sign-in screen, and it hooks the
// PC's own mouse and keyboard so they can cross over to the sender too.

func cmdAgent(args []string) error {
	logTo(filepath.Join(agentDir(), "agent.log"), false)
	cfg, key, err := loadAgentConfig()
	if err != nil {
		log.Printf("cannot load config: %v", err)
		return err
	}
	setDPIAware()
	allow := net.ParseIP(cfg.Allow)
	if allow == nil {
		log.Printf("config: allow %q is not an IP address", cfg.Allow)
		return fmt.Errorf("allow %q is not an IP address", cfg.Allow)
	}

	n := newNode(false, true, agentDir())
	// SYSTEM cannot read what the user copies, so the clipboard is handled
	// by a helper running as the signed-in user (helper.go).
	n.relayClip = true
	go n.superviseHelper()
	_ = os.RemoveAll(filepath.Join(`C:\Users\Public`, "cablemouse-clipboard")) // used by 0.4/0.5
	go func() {
		if err := n.hookLoop(); err != nil {
			log.Printf("hooks: %v (the PC's own mouse cannot cross over)", err)
		}
	}()
	log.Printf("cablemouse %s agent started; listening on %s for %s", version, cfg.Listen, cfg.Allow)

	var ln net.Listener
	for {
		ln, err = net.Listen("tcp", cfg.Listen)
		if err == nil {
			break
		}
		// The cable address may not exist yet (cable unplugged, network
		// still starting). Keep trying.
		log.Printf("listen %s: %v (retrying)", cfg.Listen, err)
		time.Sleep(5 * time.Second)
	}

	var mu sync.Mutex
	var session *secureConn
	for {
		c, err := ln.Accept()
		if err != nil {
			log.Printf("accept: %v", err)
			time.Sleep(time.Second)
			continue
		}
		host, _, _ := net.SplitHostPort(c.RemoteAddr().String())
		if ip := net.ParseIP(host); ip == nil || !ip.Equal(allow) {
			log.Printf("refused a connection from %s", host)
			c.Close()
			continue
		}
		go func(c net.Conn) {
			sc, err := serverHandshake(c, key)
			if err != nil {
				log.Printf("handshake with %s failed: %v", host, err)
				c.Close()
				return
			}
			_ = c.SetReadDeadline(time.Now().Add(10 * time.Second))
			first, err := sc.Read()
			_ = c.SetReadDeadline(time.Time{})
			if err != nil || !validMsg(first) {
				sc.Close()
				return
			}
			switch first[0] {
			case msgSession:
				mu.Lock()
				if session != nil {
					session.Close() // a newer session replaces an older one
				}
				session = sc
				mu.Unlock()
				log.Printf("sender connected from %s", host)
				n.runSession(sc, false)
				log.Printf("sender disconnected")
			case msgStatus:
				text := "--- agent.log ---\n" + tailFile(filepath.Join(agentDir(), "agent.log"), 40) +
					"\n--- service.log ---\n" + tailFile(filepath.Join(agentDir(), "service.log"), 15) +
					"\n--- update.log ---\n" + tailFile(filepath.Join(agentDir(), "update.log"), 10)
				_ = sc.Write(append([]byte{msgStatusReply}, text...))
				sc.Close()
			case msgUpdateBegin:
				receiveUpdate(sc, first)
			default:
				sc.Close()
			}
		}(c)
	}
}
