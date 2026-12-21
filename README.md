# cablemouse

Use one mouse and keyboard across two Windows PCs, copy and paste between
them, and drag files from one screen to the other. Unlike Mouse Without
Borders, it keeps working on the second PC's **sign-in screen, lock screen and
UAC prompts**, so you never need a second keyboard just to log in.

- **One pointer.** Push it off the edge of one screen and it appears on the
  other. Whichever machine the pointer is on gets *every* mouse and keyboard,
  so Alt+Tab, typing and shortcuts go where you are looking.
- **Both mice work.** A mouse or keyboard plugged into either machine can drive
  either screen.
- **Clipboard.** Text, images (screenshots) and files copied on one machine
  can be pasted on the other.
- **Drag and drop.** Drag files from File Explorer or the desktop across the
  edge and let go; they are copied to where you dropped them. A small card
  with the file's icon and name follows the pointer while you carry it.
- **Before sign-in.** On the receiving PC it runs as a Windows service, so it
  is there from boot.

## Shortcuts

| Keys | What it does |
| --- | --- |
| **Ctrl+Alt+Home** (or Scroll Lock) | Bring the pointer to the machine whose keyboard you pressed it on, in the middle of the screen |
| **Ctrl+Alt+End** | Send Ctrl+Alt+Del to the PC |
| **Ctrl+Alt+L** | Lock the machine you are controlling (Windows+L always locks the machine the keyboard is plugged into) |

## Status

Version 0.7. Windows 10 and 11, two machines: the *sender* on the left and the
*receiver* (the PC with the service) on the right. If the sender has several
monitors, the pointer crosses to and from the top-most monitor that touches the
shared edge.

Windows sometimes stops drawing the pointer on the receiver even though it
still moves and clicks (typically when no mouse is plugged in there). When that
happens while the pointer is on the receiver, cablemouse turns on **Mouse Keys**
for that session (nothing is saved), which makes Windows draw it. While Mouse
Keys is on, the receiver's number pad moves the pointer when Num Lock is off.

## How it works

```
 sender (cablemouse send)                       receiver (the PC)
 ┌───────────────────────────────┐   TCP      ┌──────────────────────────────────┐
 │ low-level mouse/keyboard      │ ◄────────► │ service (session 0, LocalSystem) │
 │ hooks, clipboard, drag        │  AES-GCM   │   └─ starts and watches ─┐       │
 └───────────────────────────────┘            │ agent (SYSTEM, console session)  │
                                              │   input, sign-in screen, hooks   │
                                              │   └─ starts and watches ─┐       │
                                              │ helper (the signed-in user)      │
                                              │   clipboard, files, drag         │
                                              └──────────────────────────────────┘
```

- **One active machine.** Both machines hook their own mouse and keyboard
  (`WH_MOUSE_LL`, `WH_KEYBOARD_LL`). The machine the pointer is on uses its own
  input normally; the other one parks and hides its pointer, swallows its local
  events and forwards them. Crossing the edge hands the pointer over.
- **Sign-in screen.** Services run in session 0, which has no screen, so the
  service starts an *agent* as SYSTEM in the console session with
  `CreateProcessAsUser`, and moves it when the console session changes. The
  agent follows the input desktop (`OpenInputDesktop` / `SetThreadDesktop`),
  which only SYSTEM may do on the secure desktops, and injects input with
  `SendInput`.
- **Ctrl+Alt+Del.** `SendSAS` only works from a service, so the agent signals
  the service, which calls it. The installer sets the `SoftwareSASGeneration`
  policy for this.
- **Clipboard and files.** Windows will not let SYSTEM read what the signed-in
  user copies in File Explorer, so the agent starts a *helper* as that user
  and relays clipboard messages to and from it over private pipes. Files and
  images travel in 256 KB chunks on a separate queue, so the pointer stays
  smooth during a large copy. Received files are saved under
  `%LOCALAPPDATA%\cablemouse\clipboard` and put on the clipboard; the previous
  set is deleted when a new one arrives.
- **Drag and drop.** A real drag cannot cross between two copies of Windows.
  When a drag that started in File Explorer or on the desktop reaches the edge,
  cablemouse cancels it, asks Explorer which items are selected (through Shell
  automation in PowerShell), sends them, and pastes them where you let go.

## Security

The receiver runs a SYSTEM program that types whatever it is sent, so read
this before you install it.

- **Whoever holds the key controls the PC.** The key lets the sender type on
  the PC's sign-in screen, and `push-update` lets it **replace the SYSTEM
  program on the PC**. Treat the key like an administrator password.
- **Network access is limited.** The agent listens on one address and port.
  Both the agent and the firewall rule accept only the sender's IP address.
- **Each side proves it has the key.** Both machines share a random 256-bit
  key. Each side proves it holds it with an HMAC-SHA256 challenge; the key
  itself is never sent.
- **Every message is encrypted and authenticated** with AES-256-GCM, with
  fresh keys for every connection and an implicit counter nonce for each
  direction. A frame that is replayed, reordered, changed or dropped fails to
  decrypt, and the connection ends.
- **The key is stored privately.** On the receiver it is in
  `%ProgramData%\cablemouse\config.json`, readable only by SYSTEM and
  Administrators. On the sender it is in `%APPDATA%\cablemouse\config.json`,
  and `keygen` never prints it.
- **Received files are checked.** Paths that try to escape the receive folder
  are refused. One transfer is limited to 2 GB and 100,000 files, and one
  image to 64 MB.
- **Use a private link.** A direct Ethernet cable between the two machines is
  ideal.

## Setup

These steps assume a direct Ethernet cable, with the sender at 10.0.0.1 and the
receiver at 10.0.0.2. Any addresses that can reach each other will work.

1. **Build the programs.** You need Go 1.27 or newer.
   ```powershell
   go build -trimpath -ldflags "-s -w" -o dist\cablemouse.exe .
   go build -trimpath -ldflags "-s -w -H windowsgui" -o dist\cablemouse-bg.exe .
   ```
2. **Make a key on the sender.**
   ```powershell
   .\dist\cablemouse.exe keygen -server 10.0.0.2:24810 -me 10.0.0.1
   ```
   This saves the key and copies the receiver's install command to the
   clipboard. The command is also saved in
   `%APPDATA%\cablemouse\pc-install-command.txt`. Keep that file private.
3. **Copy `cablemouse.exe` to the receiver**, for example to its Downloads
   folder.
4. **Install on the receiver.** Open an **Administrator** PowerShell in that
   folder and paste the install command. It:
   - copies the program to `C:\Program Files\cablemouse`
   - saves the key
   - adds a firewall rule that accepts only the sender's address
   - sets the Ctrl+Alt+Del policy
   - installs and starts the `cablemouse` service, which starts with Windows
5. **Run the sender.** Run `.\dist\cablemouse.exe send` in a window, or
   `.\dist\cablemouse.exe autostart on` to run `cablemouse-bg.exe` (no window)
   in the background whenever you sign in.
6. **Check the connection.** `cablemouse status` on the sender confirms the
   link and shows the receiver's recent log.

Turn off Mouse Without Borders (or any similar tool) on both machines. Two
tools hooking the same screen edge will fight.

## Updating

After rebuilding, run this on the sender:

```powershell
.\dist\cablemouse.exe push-update
```

It sends the new `cablemouse.exe` to the receiver, which checks it, swaps it in
(rolling back if the new one fails to start) and restarts the service. Then
restart the sender: stop `cablemouse-bg.exe`, run `autostart on` again to copy
the new version, and start it.

## Logs

- Sender: `%APPDATA%\cablemouse\sender.log`
- Receiver: `cablemouse status` on the sender shows the agent's and service's
  logs, including lines from the user helper.

## Uninstall

- **Receiver.** In an Administrator PowerShell:
  `& "C:\Program Files\cablemouse\cablemouse.exe" uninstall`
- **Sender.** Run `cablemouse autostart off`, then delete
  `%APPDATA%\cablemouse` and `%LOCALAPPDATA%\cablemouse`.

## Known limits

- **Layout is fixed:** the sender must be on the left.
- **Ctrl+Alt+Del on a keyboard** is always caught by the Windows it is plugged
  into. Use **Ctrl+Alt+End** to send it to the receiver.
- **Drag and drop** works for files dragged from File Explorer or the desktop,
  not for text or items dragged out of other programs. Use copy and paste for
  those.
- **Clipboard and drag on the receiver** need someone signed in; on the
  sign-in screen only the mouse and keyboard are shared.
- **Synthetic input can be blocked** by some anti-cheat and security software.

## License

MIT. See [LICENSE](LICENSE).
