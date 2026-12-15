package main

import (
	"bytes"
	"net"
	"testing"
)

func pair(t *testing.T, clientKey, serverKey []byte) (*secureConn, *secureConn, error, error) {
	t.Helper()
	a, b := net.Pipe()
	type res struct {
		sc  *secureConn
		err error
	}
	ch := make(chan res, 1)
	go func() {
		sc, err := serverHandshake(b, serverKey)
		if err != nil {
			b.Close()
		}
		ch <- res{sc, err}
	}()
	cc, cerr := clientHandshake(a, clientKey)
	if cerr != nil {
		a.Close()
	}
	r := <-ch
	return cc, r.sc, cerr, r.err
}

func TestHandshakeAndMessages(t *testing.T) {
	key := randomBytes(32)
	c, s, cerr, serr := pair(t, key, key)
	if cerr != nil || serr != nil {
		t.Fatalf("handshake: client %v, server %v", cerr, serr)
	}
	msgs := [][]byte{encMove(-5, 7), encKey(0x41, 0x1E, keyUp), {msgPing}}
	go func() {
		for _, m := range msgs {
			if err := c.Write(m); err != nil {
				t.Error(err)
			}
		}
	}()
	for _, want := range msgs {
		got, err := s.Read()
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(got, want) || !validMsg(got) {
			t.Fatalf("got %x want %x", got, want)
		}
	}
	go func() { _ = s.Write(encY(msgLeave, 1234)) }()
	got, err := c.Read()
	if err != nil || !bytes.Equal(got, encY(msgLeave, 1234)) {
		t.Fatalf("reverse direction: %x %v", got, err)
	}
}

func TestWrongKeyIsRejected(t *testing.T) {
	_, _, cerr, _ := pair(t, randomBytes(32), randomBytes(32))
	if cerr == nil {
		t.Fatal("client accepted a server with a different key")
	}
}

func TestTamperedFrameIsRejected(t *testing.T) {
	key := randomBytes(32)
	sendKey, recvKey := randomBytes(32), randomBytes(32)
	_ = key
	w := &secureConn{send: newGCM(sendKey)}
	r := &secureConn{recv: newGCM(sendKey)}
	_ = recvKey
	ct := w.send.Seal(nil, counterNonce(0), encMove(1, 1), nil)
	ct[3] ^= 1
	if _, err := r.recv.Open(nil, counterNonce(0), ct, nil); err == nil {
		t.Fatal("tampered frame decrypted")
	}
	// A replayed frame (old counter) must not decrypt at the new counter.
	ct2 := w.send.Seal(nil, counterNonce(0), encMove(1, 1), nil)
	if _, err := r.recv.Open(nil, counterNonce(1), ct2, nil); err == nil {
		t.Fatal("replayed frame decrypted")
	}
}
