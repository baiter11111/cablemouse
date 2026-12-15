package main

import (
	"bufio"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Wire format
//
// Handshake (both sides hold the same 32-byte key K):
//   sender -> PC : "CABLEMOUSE1" || Nc (32 random bytes)
//   PC -> sender : Ns (32 random bytes) || HMAC(K, "server" || Nc || Ns)
//   sender -> PC : HMAC(K, "client" || Nc || Ns)
// Each side proves it knows K without revealing it. Per-connection keys are
// HMAC(K, "c2s"||Nc||Ns) and HMAC(K, "s2c"||Nc||Ns).
//
// After the handshake, every message is a frame:
//   uint32 little-endian length || AES-256-GCM ciphertext
// The GCM nonce is a per-direction counter that is never sent, so a frame
// that is replayed, reordered or dropped fails to decrypt and ends the
// connection. Fresh Nc/Ns mean frames from an old connection are useless.

const magic = "CABLEMOUSE1"

type secureConn struct {
	c       net.Conn
	r       *bufio.Reader
	send    cipher.AEAD
	recv    cipher.AEAD
	sendCtr uint64
	recvCtr uint64
	wmu     sync.Mutex
}

func hmacOf(key []byte, parts ...[]byte) []byte {
	h := hmac.New(sha256.New, key)
	for _, p := range parts {
		h.Write(p)
	}
	return h.Sum(nil)
}

func newGCM(k []byte) cipher.AEAD {
	b, err := aes.NewCipher(k)
	if err != nil {
		panic(err)
	}
	a, err := cipher.NewGCM(b)
	if err != nil {
		panic(err)
	}
	return a
}

func randomBytes(n int) []byte {
	b := make([]byte, n)
	if _, err := rand.Read(b); err != nil {
		panic(err)
	}
	return b
}

func clientHandshake(c net.Conn, key []byte) (*secureConn, error) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.SetDeadline(time.Time{})
	nc := randomBytes(32)
	if _, err := c.Write(append([]byte(magic), nc...)); err != nil {
		return nil, err
	}
	reply := make([]byte, 64)
	if _, err := io.ReadFull(c, reply); err != nil {
		return nil, fmt.Errorf("no handshake reply: %w", err)
	}
	ns, proof := reply[:32], reply[32:]
	if !hmac.Equal(proof, hmacOf(key, []byte("server"), nc, ns)) {
		return nil, errors.New("the PC does not have the same key")
	}
	if _, err := c.Write(hmacOf(key, []byte("client"), nc, ns)); err != nil {
		return nil, err
	}
	return &secureConn{
		c:    c,
		r:    bufio.NewReader(c),
		send: newGCM(hmacOf(key, []byte("c2s"), nc, ns)),
		recv: newGCM(hmacOf(key, []byte("s2c"), nc, ns)),
	}, nil
}

func serverHandshake(c net.Conn, key []byte) (*secureConn, error) {
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	defer c.SetDeadline(time.Time{})
	hello := make([]byte, len(magic)+32)
	if _, err := io.ReadFull(c, hello); err != nil {
		return nil, err
	}
	if string(hello[:len(magic)]) != magic {
		return nil, errors.New("not a cablemouse client")
	}
	nc := hello[len(magic):]
	ns := randomBytes(32)
	if _, err := c.Write(append(append([]byte{}, ns...), hmacOf(key, []byte("server"), nc, ns)...)); err != nil {
		return nil, err
	}
	proof := make([]byte, 32)
	if _, err := io.ReadFull(c, proof); err != nil {
		return nil, err
	}
	if !hmac.Equal(proof, hmacOf(key, []byte("client"), nc, ns)) {
		return nil, errors.New("client does not have the key")
	}
	return &secureConn{
		c:    c,
		r:    bufio.NewReader(c),
		send: newGCM(hmacOf(key, []byte("s2c"), nc, ns)),
		recv: newGCM(hmacOf(key, []byte("c2s"), nc, ns)),
	}, nil
}

func counterNonce(n uint64) []byte {
	nonce := make([]byte, 12)
	binary.BigEndian.PutUint64(nonce[4:], n)
	return nonce
}

const maxFrame = 1 << 20

func (s *secureConn) Write(msg []byte) error {
	s.wmu.Lock()
	defer s.wmu.Unlock()
	ct := s.send.Seal(nil, counterNonce(s.sendCtr), msg, nil)
	s.sendCtr++
	buf := make([]byte, 4+len(ct))
	binary.LittleEndian.PutUint32(buf, uint32(len(ct)))
	copy(buf[4:], ct)
	_ = s.c.SetWriteDeadline(time.Now().Add(5 * time.Second))
	_, err := s.c.Write(buf)
	return err
}

func (s *secureConn) Read() ([]byte, error) {
	var hdr [4]byte
	if _, err := io.ReadFull(s.r, hdr[:]); err != nil {
		return nil, err
	}
	n := binary.LittleEndian.Uint32(hdr[:])
	if n < 16 || n > maxFrame {
		return nil, fmt.Errorf("bad frame length %d", n)
	}
	ct := make([]byte, n)
	if _, err := io.ReadFull(s.r, ct); err != nil {
		return nil, err
	}
	msg, err := s.recv.Open(nil, counterNonce(s.recvCtr), ct, nil)
	if err != nil {
		return nil, errors.New("frame failed authentication")
	}
	s.recvCtr++
	if len(msg) == 0 {
		return nil, errors.New("empty message")
	}
	return msg, nil
}

func (s *secureConn) Close() error { return s.c.Close() }
