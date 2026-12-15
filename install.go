package main

import (
	"encoding/hex"
	"errors"
	"flag"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/windows"
	"golang.org/x/sys/windows/registry"
	"golang.org/x/sys/windows/svc"
	"golang.org/x/sys/windows/svc/mgr"
)

// keygen: run on the sender. Creates the shared key, saves it, and copies the
// PC's install command to the clipboard. The key is never printed, so it
// does not end up in terminal scrollback or logs.
func cmdKeygen(args []string) error {
	fs := flag.NewFlagSet("keygen", flag.ExitOnError)
	server := fs.String("server", "10.0.0.2:24810", "the PC's address and port")
	me := fs.String("me", "10.0.0.1", "this machine's address on the link to the PC")
	force := fs.Bool("force", false, "replace an existing key")
	_ = fs.Parse(args)

	host, port, err := net.SplitHostPort(*server)
	if err != nil || net.ParseIP(host) == nil {
		return fmt.Errorf("-server must be IP:PORT, got %q", *server)
	}
	if net.ParseIP(*me) == nil {
		return fmt.Errorf("-me must be an IP address, got %q", *me)
	}
	path := filepath.Join(senderDir(), "config.json")
	if _, err := os.Stat(path); err == nil && !*force {
		return fmt.Errorf("%s already exists; use -force to make a new key (the PC must then be reinstalled)", path)
	}
	key := hex.EncodeToString(randomBytes(32))
	if err := writeJSON(path, senderConfig{Key: key, Server: *server}); err != nil {
		return err
	}

	pcCmd := fmt.Sprintf(`$e = Get-ChildItem "$env:USERPROFILE\Desktop","$env:USERPROFILE\Downloads" -Recurse -Filter cablemouse.exe -EA SilentlyContinue | Select -First 1; & $e.FullName install -key %s -listen %s -allow %s`,
		key, net.JoinHostPort(host, port), *me)
	if err := os.WriteFile(filepath.Join(senderDir(), "pc-install-command.txt"), []byte(pcCmd+"\r\n"), 0o600); err != nil {
		return err
	}
	clip := exec.Command("clip")
	clip.Stdin = strings.NewReader(pcCmd)
	clipErr := clip.Run()

	fmt.Printf("Saved a new key to %s\n", path)
	fmt.Printf("The PC's install command is in %s\n", filepath.Join(senderDir(), "pc-install-command.txt"))
	if clipErr == nil {
		fmt.Println("It is also on the clipboard. Paste it into an Administrator PowerShell on the PC.")
	}
	return nil
}

func isElevated() bool {
	return windows.GetCurrentProcessToken().IsElevated()
}

// install: run on the receiving PC, elevated.
func cmdInstall(args []string) error {
	fs := flag.NewFlagSet("install", flag.ExitOnError)
	keyHex := fs.String("key", "", "the 64-hex-character key from 'keygen'")
	listen := fs.String("listen", "", "this PC's address and port to listen on, e.g. 10.0.0.2:24810")
	allow := fs.String("allow", "", "the sender's IP address; every other address is refused")
	_ = fs.Parse(args)

	if !isElevated() {
		return errors.New("run this in an Administrator PowerShell")
	}
	if _, err := decodeKey(*keyHex); err != nil {
		return err
	}
	host, portStr, err := net.SplitHostPort(*listen)
	if err != nil || net.ParseIP(host) == nil {
		return fmt.Errorf("-listen must be IP:PORT, got %q", *listen)
	}
	if _, err := strconv.Atoi(portStr); err != nil {
		return fmt.Errorf("bad port %q", portStr)
	}
	if net.ParseIP(*allow) == nil {
		return fmt.Errorf("-allow must be an IP address, got %q", *allow)
	}

	self, err := os.Executable()
	if err != nil {
		return err
	}
	dstDir := filepath.Join(os.Getenv("ProgramFiles"), "cablemouse")
	dst := filepath.Join(dstDir, "cablemouse.exe")

	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()

	fmt.Println("1/6 Removing any older copy of the service...")
	if err := removeService(m); err != nil {
		return err
	}

	fmt.Println("2/6 Copying the program to", dst)
	if err := os.MkdirAll(dstDir, 0o755); err != nil {
		return err
	}
	if !strings.EqualFold(filepath.Clean(self), filepath.Clean(dst)) {
		if err := copyFileRetry(self, dst); err != nil {
			return err
		}
	}

	fmt.Println("3/6 Saving the key where only SYSTEM and Administrators can read it...")
	dir := agentDir()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return err
	}
	if out, err := exec.Command("icacls", dir, "/inheritance:r", "/grant:r", "*S-1-5-18:(OI)(CI)F", "*S-1-5-32-544:(OI)(CI)F").CombinedOutput(); err != nil {
		return fmt.Errorf("icacls: %v: %s", err, out)
	}
	if err := writeJSON(filepath.Join(dir, "config.json"), agentConfig{Key: *keyHex, Listen: *listen, Allow: *allow}); err != nil {
		return err
	}

	fmt.Println("4/6 Opening the firewall for", *allow, "only, on port", portStr+"...")
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=cablemouse").Run()
	if out, err := exec.Command("netsh", "advfirewall", "firewall", "add", "rule", "name=cablemouse",
		"dir=in", "action=allow", "protocol=TCP", "localport="+portStr, "localip="+host,
		"remoteip="+*allow, "program="+dst, "profile=any").CombinedOutput(); err != nil {
		return fmt.Errorf("firewall: %v: %s", err, out)
	}

	fmt.Println("5/6 Allowing Ctrl+Alt+Del to be sent by a service...")
	k, _, err := registry.CreateKey(registry.LOCAL_MACHINE, `SOFTWARE\Microsoft\Windows\CurrentVersion\Policies\System`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	err = k.SetDWordValue("SoftwareSASGeneration", 3)
	k.Close()
	if err != nil {
		return err
	}

	fmt.Println("6/6 Installing and starting the service...")
	var s *mgr.Service
	for i := 0; i < 20; i++ {
		s, err = m.CreateService(serviceName, dst, mgr.Config{
			DisplayName: "cablemouse",
			Description: "Receives mouse and keyboard input from another PC, including on the sign-in screen.",
			StartType:   mgr.StartAutomatic,
		}, "service")
		if err == nil || !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
			break
		}
		time.Sleep(500 * time.Millisecond)
	}
	if err != nil {
		return fmt.Errorf("create service: %w", err)
	}
	defer s.Close()
	_ = s.SetRecoveryActions([]mgr.RecoveryAction{
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 5 * time.Second},
		{Type: mgr.ServiceRestart, Delay: 30 * time.Second},
	}, 3600)
	if err := s.Start(); err != nil {
		return fmt.Errorf("start service: %w", err)
	}
	fmt.Println("Done. cablemouse is running and will start with Windows, before anyone signs in.")
	return nil
}

func removeService(m *mgr.Mgr) error {
	s, err := m.OpenService(serviceName)
	if err != nil {
		return nil // not installed
	}
	defer s.Close()
	if st, err := s.Query(); err == nil && st.State != svc.Stopped {
		_, _ = s.Control(svc.Stop)
		for i := 0; i < 40; i++ {
			if st, err := s.Query(); err != nil || st.State == svc.Stopped {
				break
			}
			time.Sleep(250 * time.Millisecond)
		}
	}
	if err := s.Delete(); err != nil && !errors.Is(err, windows.ERROR_SERVICE_MARKED_FOR_DELETE) {
		return fmt.Errorf("delete old service: %w", err)
	}
	return nil
}

func copyFileRetry(src, dst string) error {
	var err error
	for i := 0; i < 20; i++ {
		if err = copyFile(src, dst); err == nil {
			return nil
		}
		time.Sleep(500 * time.Millisecond) // the old agent may still be exiting
	}
	return err
}

func copyFile(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".new"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}

func cmdUninstall(args []string) error {
	if !isElevated() {
		return errors.New("run this in an Administrator PowerShell")
	}
	m, err := mgr.Connect()
	if err != nil {
		return err
	}
	defer m.Disconnect()
	if err := removeService(m); err != nil {
		return err
	}
	_ = exec.Command("netsh", "advfirewall", "firewall", "delete", "rule", "name=cablemouse").Run()
	time.Sleep(time.Second)
	_ = os.RemoveAll(agentDir())
	_ = os.RemoveAll(filepath.Join(os.Getenv("ProgramFiles"), "cablemouse"))
	fmt.Println("Removed the service, its firewall rule, its key and its program files.")
	fmt.Println(`The SoftwareSASGeneration policy (HKLM\...\Policies\System) was left as it is.`)
	return nil
}

// autostart: run on the sender. Starts the windowless build at sign-in.
func cmdAutostart(args []string) error {
	if len(args) != 1 || (args[0] != "on" && args[0] != "off") {
		return errors.New("usage: cablemouse autostart on|off")
	}
	k, _, err := registry.CreateKey(registry.CURRENT_USER, `Software\Microsoft\Windows\CurrentVersion\Run`, registry.SET_VALUE)
	if err != nil {
		return err
	}
	defer k.Close()
	if args[0] == "off" {
		_ = k.DeleteValue("cablemouse")
		fmt.Println("The sender will no longer start when you sign in.")
		return nil
	}
	self, err := os.Executable()
	if err != nil {
		return err
	}
	bg := filepath.Join(filepath.Dir(self), "cablemouse-bg.exe")
	if _, err := os.Stat(bg); err != nil {
		return fmt.Errorf("need cablemouse-bg.exe next to cablemouse.exe: %w", err)
	}
	dir := filepath.Join(os.Getenv("LOCALAPPDATA"), "cablemouse")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	dst := filepath.Join(dir, "cablemouse-bg.exe")
	if err := copyFile(bg, dst); err != nil {
		return err
	}
	if err := k.SetStringValue("cablemouse", `"`+dst+`"`); err != nil {
		return err
	}
	fmt.Println("The sender will start in the background when you sign in:", dst)
	return nil
}
