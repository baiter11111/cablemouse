// cablemouse shares one mouse and keyboard between two Windows PCs over a
// network link, and keeps working on the receiving PC's sign-in screen, lock
// screen and UAC prompts.
package main

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
)

const version = "0.7.5"

func usage() {
	fmt.Fprint(os.Stderr, `cablemouse `+version+`
Share one mouse and keyboard between two Windows PCs, sign-in screen included.

On the machine with the mouse and keyboard (the "sender"):
  cablemouse keygen [-server HOST:PORT] [-me IP]
                     create a shared key, save it, and copy the PC install
                     command to the clipboard (the key is never printed)
  cablemouse send    run the sender in this window (Ctrl+C to stop)
  cablemouse status  show the receiving PC's recent log
  cablemouse push-update [EXE]
                     send a new version to the PC and restart it there
  cablemouse autostart on|off
                     start the sender in the background when you sign in

On the receiving PC, in an Administrator PowerShell:
  cablemouse install -key HEX -listen IP:PORT -allow SENDER_IP
  cablemouse uninstall

Shortcuts:
  Ctrl+Alt+Home      bring the pointer to this machine's screen (Scroll Lock too)
  Ctrl+Alt+End       send Ctrl+Alt+Del to the PC
  Ctrl+Alt+L         lock the machine you are controlling
`)
}

func main() {
	// The windowless build (cablemouse-bg.exe) has no console to print usage
	// to; started with no arguments, it runs the sender.
	if len(os.Args) < 2 && strings.Contains(strings.ToLower(filepath.Base(os.Args[0])), "-bg") {
		os.Args = append(os.Args, "send")
	}
	if len(os.Args) < 2 {
		usage()
		os.Exit(2)
	}
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "keygen":
		err = cmdKeygen(args)
	case "send":
		err = cmdSend(args)
	case "status":
		err = cmdStatus(args)
	case "autostart":
		err = cmdAutostart(args)
	case "install":
		err = cmdInstall(args)
	case "uninstall":
		err = cmdUninstall(args)
	case "service":
		err = cmdService(args)
	case "agent":
		err = cmdAgent(args)
	case "push-update":
		err = cmdPushUpdate(args)
	case "selfupdate":
		err = cmdSelfUpdate(args)
	case "userhelper":
		err = cmdUserHelper(args)
	case "version", "-v", "--version":
		fmt.Println(version)
	default:
		usage()
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}
