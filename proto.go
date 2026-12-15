package main

import "encoding/binary"

// Message types. The first byte of every decrypted message is its type.
// Input messages flow in whichever direction control is going.
const (
	msgMove        byte = 1  // int32 dx, int32 dy (relative pixels)
	msgButton      byte = 2  // byte button (1 left, 2 right, 3 middle, 4 X1, 5 X2), byte down
	msgWheel       byte = 3  // int16 delta, byte horizontal
	msgKey         byte = 4  // uint16 vk, uint16 scan, byte flags (keyExtended|keyUp)
	msgEnter       byte = 5  // uint16 y: "I'm handing you the pointer, enter at y (0..65535)"
	msgLeave       byte = 6  // uint16 y: "the pointer left my screen at y, take it back"
	msgSAS         byte = 7  // Ctrl+Alt+Del (only the receiving PC acts on it)
	msgPing        byte = 8  //
	msgPong        byte = 9  //
	msgRelease     byte = 10 // "I took control back: release every key and button"
	msgStatus      byte = 11 // request the PC's log
	msgStatusReply byte = 12 // text
	msgTakeBack    byte = 13 // "someone used my own mouse: stop sending me input"
	msgClipboard   byte = 14 // UTF-8 text
	msgSession     byte = 15 // first message of the long-lived input connection
	msgUpdateBegin byte = 16 // uint32 size, [32]byte sha256
	msgUpdateChunk byte = 17 // bytes
	msgUpdateEnd   byte = 18 //
	msgUpdateReply byte = 19 // text
	msgLock        byte = 20 // lock the machine (Windows+L)
	msgClaim       byte = 21 // "the pointer is mine now: forward your input to me"
	msgBulkBegin   byte = 22 // a copied image or files: see bulk.go
	msgBulkData    byte = 23
	msgBulkEnd     byte = 24
	msgEnterDrag   byte = 25 // uint16 y: like msgEnter, in the middle of a file drag
	msgClipWritten byte = 26 // user helper -> agent: the partner's clipboard content is in place
	msgLogLine     byte = 27 // user helper -> agent: a line for the agent's log
	msgDragCopy    byte = 28 // (0.6.2 only, no longer sent)
	msgDragFrom    byte = 29 // agent -> user helper: uint64 hwnd, byte desktop: send what is dragged from there
)

// msgLeave, msgRelease and msgTakeBack belonged to the 0.2.0 protocol and
// are no longer sent.

const (
	keyExtended byte = 1
	keyUp       byte = 2
)

func encMove(dx, dy int32) []byte {
	b := make([]byte, 9)
	b[0] = msgMove
	binary.LittleEndian.PutUint32(b[1:], uint32(dx))
	binary.LittleEndian.PutUint32(b[5:], uint32(dy))
	return b
}

func encButton(btn byte, down bool) []byte {
	d := byte(0)
	if down {
		d = 1
	}
	return []byte{msgButton, btn, d}
}

func encWheel(delta int16, horizontal bool) []byte {
	b := make([]byte, 4)
	b[0] = msgWheel
	binary.LittleEndian.PutUint16(b[1:], uint16(delta))
	if horizontal {
		b[3] = 1
	}
	return b
}

func encKey(vk, scan uint16, flags byte) []byte {
	b := make([]byte, 6)
	b[0] = msgKey
	binary.LittleEndian.PutUint16(b[1:], vk)
	binary.LittleEndian.PutUint16(b[3:], scan)
	b[5] = flags
	return b
}

func encY(t byte, y uint16) []byte {
	b := make([]byte, 3)
	b[0] = t
	binary.LittleEndian.PutUint16(b[1:], y)
	return b
}

func decY(m []byte) uint16 { return binary.LittleEndian.Uint16(m[1:]) }

// msgLen is the exact length of each fixed-size message. Types not listed
// carry a variable-length payload.
var msgLen = map[byte]int{
	msgMove: 9, msgButton: 3, msgWheel: 4, msgKey: 6, msgEnter: 3, msgLeave: 3,
	msgSAS: 1, msgPing: 1, msgPong: 1, msgRelease: 1, msgStatus: 1,
	msgTakeBack: 1, msgSession: 1, msgUpdateBegin: 37, msgUpdateEnd: 1, msgLock: 1, msgClaim: 1, msgEnterDrag: 3, msgClipWritten: 1, msgDragCopy: 1, msgDragFrom: 10,
}

var variableMsg = map[byte]bool{
	msgStatusReply: true, msgClipboard: true, msgUpdateChunk: true, msgUpdateReply: true,
	msgBulkBegin: true, msgBulkData: true, msgBulkEnd: true, msgLogLine: true,
}

func validMsg(m []byte) bool {
	if len(m) == 0 {
		return false
	}
	if variableMsg[m[0]] {
		return true
	}
	n, ok := msgLen[m[0]]
	return ok && len(m) == n
}
