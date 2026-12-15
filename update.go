package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"log"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// push-update sends a new cablemouse.exe to the PC over the authenticated
// link. The PC's agent checks its SHA-256, saves it next to the installed
// program and starts it with 'selfupdate', which swaps the files and restarts
// the service. Only a machine holding the key can do this, the same trust
// that already lets it type on the PC.

const maxUpdate = 64 << 20

func cmdPushUpdate(args []string) error {
	path := ""
	if len(args) > 0 {
		path = args[0]
	} else {
		self, err := os.Executable()
		if err != nil {
			return err
		}
		path = self
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}
	cfg, key, err := loadSenderConfig()
	if err != nil {
		return err
	}
	sc, err := dialPC(cfg.Server, key)
	if err != nil {
		return fmt.Errorf("cannot reach the PC at %s: %w", cfg.Server, err)
	}
	defer sc.Close()

	sum := sha256.Sum256(data)
	begin := make([]byte, 37)
	begin[0] = msgUpdateBegin
	binary.LittleEndian.PutUint32(begin[1:], uint32(len(data)))
	copy(begin[5:], sum[:])
	if err := sc.Write(begin); err != nil {
		return err
	}
	for off := 0; off < len(data); off += 512 << 10 {
		end := min(off+512<<10, len(data))
		if err := sc.Write(append([]byte{msgUpdateChunk}, data[off:end]...)); err != nil {
			return err
		}
	}
	if err := sc.Write([]byte{msgUpdateEnd}); err != nil {
		return err
	}
	_ = sc.c.SetReadDeadline(time.Now().Add(30 * time.Second))
	for {
		m, err := sc.Read()
		if err != nil {
			return err
		}
		if m[0] == msgUpdateReply {
			fmt.Println(string(m[1:]))
			return nil
		}
	}
}

// receiveUpdate runs in the agent for a connection that opened with
// msgUpdateBegin.
func receiveUpdate(sc *secureConn, begin []byte) {
	defer sc.Close()
	reply := func(s string) { _ = sc.Write(append([]byte{msgUpdateReply}, s...)) }
	size := binary.LittleEndian.Uint32(begin[1:])
	want := begin[5:37]
	if size == 0 || size > maxUpdate {
		reply("refused: bad size")
		return
	}
	var buf bytes.Buffer
	for {
		_ = sc.c.SetReadDeadline(time.Now().Add(15 * time.Second))
		m, err := sc.Read()
		if err != nil {
			log.Printf("update aborted: %v", err)
			return
		}
		if m[0] == msgUpdateEnd {
			break
		}
		if m[0] != msgUpdateChunk || buf.Len()+len(m)-1 > int(size) {
			reply("refused: unexpected data")
			return
		}
		buf.Write(m[1:])
	}
	got := sha256.Sum256(buf.Bytes())
	if buf.Len() != int(size) || !bytes.Equal(got[:], want) {
		reply("refused: the file arrived damaged")
		return
	}
	self, err := os.Executable()
	if err != nil {
		reply("failed: " + err.Error())
		return
	}
	staged := filepath.Join(filepath.Dir(self), "cablemouse.new.exe")
	if err := os.WriteFile(staged, buf.Bytes(), 0o755); err != nil {
		reply("failed to save: " + err.Error())
		return
	}
	cmd := exec.Command(staged, "selfupdate")
	cmd.SysProcAttr = &syscall.SysProcAttr{CreationFlags: windows.CREATE_NO_WINDOW | windows.CREATE_NEW_PROCESS_GROUP}
	if err := cmd.Start(); err != nil {
		reply("failed to start the updater: " + err.Error())
		return
	}
	log.Printf("received an update (%d bytes); restarting", size)
	reply(fmt.Sprintf("The PC accepted the update (%d bytes) and is restarting cablemouse.", size))
}

// cmdSelfUpdate runs from cablemouse.new.exe on the PC, as SYSTEM. It stops
// the service, swaps the program file and starts the service again.
func cmdSelfUpdate(args []string) error {
	logTo(filepath.Join(agentDir(), "update.log"), false)
	self, err := os.Executable()
	if err != nil {
		return err
	}
	dst := filepath.Join(filepath.Dir(self), "cablemouse.exe")
	old := dst + ".old"
	if filepath.Clean(self) == filepath.Clean(dst) {
		return errors.New("selfupdate must run from the staged copy")
	}
	time.Sleep(time.Second) // let the agent finish its reply
	m, err := mgr.Connect()
	if err != nil {
		log.Printf("update: %v", err)
		return err
	}
	defer m.Disconnect()
	s, err := m.OpenService(serviceName)
	if err != nil {
		log.Printf("update: %v", err)
		return err
	}
	defer s.Close()
	_, _ = s.Control(svc.Stop)
	for i := 0; i < 60; i++ {
		if st, err := s.Query(); err != nil || st.State == svc.Stopped {
			break
		}
		time.Sleep(250 * time.Millisecond)
	}
	_ = os.Remove(old)
	if err := os.Rename(dst, old); err != nil {
		log.Printf("update: cannot move the old program aside: %v", err)
		_ = s.Start()
		return err
	}
	if err := copyFileRetry(self, dst); err != nil {
		log.Printf("update: cannot install the new program: %v; rolling back", err)
		_ = os.Rename(old, dst)
		_ = s.Start()
		return err
	}
	if err := s.Start(); err != nil {
		log.Printf("update: new program would not start (%v); rolling back", err)
		_ = os.Remove(dst)
		_ = os.Rename(old, dst)
		_ = s.Start()
		return err
	}
	log.Printf("updated to %s and restarted", version)
	return nil
}
