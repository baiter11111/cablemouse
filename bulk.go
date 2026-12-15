package main

import (
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// Bulk transfers carry copied images and files. They share the input
// connection but sit in their own small queue, and the writer always sends
// waiting mouse and keyboard events first, so a big copy never makes the
// pointer stutter.
//
//   msgBulkBegin  uint32 id, byte kind, uint32 count, then per entry:
//                 uint16 name length, name (UTF-8, '/'-separated, relative),
//                 uint64 size, byte isDir
//   msgBulkData   uint32 id, uint32 entry index, data (entries in order)
//   msgBulkEnd    uint32 id
//
// Received files land in a fresh folder (on the PC under
// C:\Users\Public\cablemouse-clipboard, on the sender under
// %LOCALAPPDATA%\cablemouse\clipboard), and the clipboard then lists them as
// if they had been copied in File Explorer there. Older received copies are
// deleted when a new one arrives.

const (
	bulkChunk     = 256 << 10
	maxBulkTotal  = 2 << 30
	maxBulkFiles  = 100000
	maxImageBytes = 64 << 20
)

type bulkEntry struct {
	name string
	size uint64
	dir  bool
}

type incoming struct {
	kind    byte
	entries []bulkEntry
	base    string
	f       *os.File
	fIdx    int
	written uint64
	buf     []byte
}

func encBulkBegin(id uint32, kind byte, entries []bulkEntry) []byte {
	b := []byte{msgBulkBegin, 0, 0, 0, 0, kind, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(b[1:], id)
	binary.LittleEndian.PutUint32(b[6:], uint32(len(entries)))
	for _, e := range entries {
		b = binary.LittleEndian.AppendUint16(b, uint16(len(e.name)))
		b = append(b, e.name...)
		b = binary.LittleEndian.AppendUint64(b, e.size)
		d := byte(0)
		if e.dir {
			d = 1
		}
		b = append(b, d)
	}
	return b
}

func decBulkBegin(m []byte) (uint32, byte, []bulkEntry, error) {
	if len(m) < 10 {
		return 0, 0, nil, errors.New("short")
	}
	id := binary.LittleEndian.Uint32(m[1:])
	kind := m[5]
	count := int(binary.LittleEndian.Uint32(m[6:]))
	if count > maxBulkFiles {
		return 0, 0, nil, errors.New("too many entries")
	}
	p := m[10:]
	entries := make([]bulkEntry, 0, count)
	for i := 0; i < count; i++ {
		if len(p) < 2 {
			return 0, 0, nil, errors.New("short")
		}
		n := int(binary.LittleEndian.Uint16(p))
		if len(p) < 2+n+9 {
			return 0, 0, nil, errors.New("short")
		}
		e := bulkEntry{name: string(p[2 : 2+n]), size: binary.LittleEndian.Uint64(p[2+n:]), dir: p[2+n+8] == 1}
		entries = append(entries, e)
		p = p[2+n+9:]
	}
	return id, kind, entries, nil
}

func encBulkData(id uint32, idx int, data []byte) []byte {
	b := make([]byte, 9, 9+len(data))
	b[0] = msgBulkData
	binary.LittleEndian.PutUint32(b[1:], id)
	binary.LittleEndian.PutUint32(b[5:], uint32(idx))
	return append(b, data...)
}

func encBulkEnd(id uint32) []byte {
	b := []byte{msgBulkEnd, 0, 0, 0, 0}
	binary.LittleEndian.PutUint32(b[1:], id)
	return b
}

// sendBulk waits for room in the bulk queue; it gives up if the link is
// down or stalled.
func (n *node) sendBulk(m []byte) bool {
	select {
	case n.bulk <- m:
		return true
	case <-time.After(30 * time.Second):
		return false
	}
}

func (n *node) sendImage(dib []byte) {
	id := n.bulkID.Add(1)
	if !n.sendBulk(encBulkBegin(id, clipImage, []bulkEntry{{name: "image", size: uint64(len(dib))}})) {
		return
	}
	for off := 0; off < len(dib); off += bulkChunk {
		if !n.sendBulk(encBulkData(id, 0, dib[off:min(off+bulkChunk, len(dib))])) {
			log.Printf("clipboard: image transfer stalled")
			return
		}
	}
	n.sendBulk(encBulkEnd(id))
	log.Printf("clipboard: image sent")
}

func (n *node) sendFiles(paths []string) {
	var entries []bulkEntry
	var sources []string
	var total uint64
	for _, p := range paths {
		parent := filepath.Dir(p)
		err := filepath.WalkDir(p, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			rel, err := filepath.Rel(parent, path)
			if err != nil {
				return err
			}
			e := bulkEntry{name: filepath.ToSlash(rel), dir: d.IsDir()}
			if !d.IsDir() {
				if !d.Type().IsRegular() {
					return nil // skip links and devices
				}
				info, err := d.Info()
				if err != nil {
					return err
				}
				e.size = uint64(info.Size())
				total += e.size
			}
			entries = append(entries, e)
			sources = append(sources, path)
			if total > maxBulkTotal || len(entries) > maxBulkFiles {
				return errors.New("too big")
			}
			return nil
		})
		if err != nil {
			log.Printf("clipboard: not sending the copied files: %v (limit %d GB, %d files)", err, maxBulkTotal>>30, maxBulkFiles)
			return
		}
	}
	id := n.bulkID.Add(1)
	start := time.Now()
	if !n.sendBulk(encBulkBegin(id, clipFiles, entries)) {
		return
	}
	buf := make([]byte, bulkChunk)
	for i, e := range entries {
		if e.dir {
			continue
		}
		f, err := os.Open(sources[i])
		if err != nil {
			log.Printf("clipboard: cannot read %s: %v", sources[i], err)
			continue // the receiver fills the gap with an empty file
		}
		for {
			k, err := f.Read(buf)
			if k > 0 && !n.sendBulk(encBulkData(id, i, buf[:k])) {
				f.Close()
				log.Printf("clipboard: file transfer stalled")
				return
			}
			if err == io.EOF {
				break
			}
			if err != nil {
				log.Printf("clipboard: reading %s: %v", sources[i], err)
				break
			}
		}
		f.Close()
	}
	n.sendBulk(encBulkEnd(id))
	log.Printf("clipboard: sent %d item(s), %d MB in %.1fs", len(entries), total>>20, time.Since(start).Seconds())
}

// safeRel checks a received relative path cannot escape its folder.
func safeRel(name string) (string, bool) {
	if name == "" || strings.ContainsAny(name, ":\\") || strings.HasPrefix(name, "/") {
		return "", false
	}
	for _, part := range strings.Split(name, "/") {
		if part == "" || part == "." || part == ".." {
			return "", false
		}
	}
	return filepath.FromSlash(name), true
}

// handleBulk runs on the connection's reader goroutine only.
func (n *node) handleBulk(m []byte) {
	switch m[0] {
	case msgBulkBegin:
		id, kind, entries, err := decBulkBegin(m)
		if err != nil {
			log.Printf("clipboard: bad transfer header: %v", err)
			return
		}
		in := &incoming{kind: kind, entries: entries, fIdx: -1}
		switch kind {
		case clipImage:
			if len(entries) != 1 || entries[0].size > maxImageBytes {
				return
			}
			in.buf = make([]byte, 0, entries[0].size)
		case clipFiles:
			_ = os.MkdirAll(n.recvDir, 0o755)
			if old, err := os.ReadDir(n.recvDir); err == nil {
				for _, o := range old {
					_ = os.RemoveAll(filepath.Join(n.recvDir, o.Name()))
				}
			}
			in.base = filepath.Join(n.recvDir, fmt.Sprint(time.Now().UnixNano()))
			for _, e := range entries {
				rel, ok := safeRel(e.name)
				if !ok {
					log.Printf("clipboard: refusing an unsafe file name")
					return
				}
				full := filepath.Join(in.base, rel)
				if e.dir {
					_ = os.MkdirAll(full, 0o755)
				} else {
					_ = os.MkdirAll(filepath.Dir(full), 0o755)
					if f, err := os.Create(full); err == nil {
						f.Close() // exists even if empty or unreadable on the other side
					}
				}
			}
		default:
			return
		}
		n.incoming[id] = in
		if kind == clipFiles && n.dropPending.Load() {
			setGhostItems(topNames(entries))
		}
	case msgBulkData:
		if len(m) < 9 {
			return
		}
		id := binary.LittleEndian.Uint32(m[1:])
		idx := int(binary.LittleEndian.Uint32(m[5:]))
		in := n.incoming[id]
		if in == nil || idx < 0 || idx >= len(in.entries) {
			return
		}
		data := m[9:]
		if in.kind == clipImage {
			if uint64(len(in.buf)+len(data)) <= in.entries[0].size {
				in.buf = append(in.buf, data...)
			}
			return
		}
		if in.fIdx != idx {
			if in.f != nil {
				in.f.Close()
				in.f = nil
			}
			rel, _ := safeRel(in.entries[idx].name)
			f, err := os.OpenFile(filepath.Join(in.base, rel), os.O_WRONLY|os.O_TRUNC|os.O_CREATE, 0o644)
			if err != nil {
				log.Printf("clipboard: cannot write a received file: %v", err)
				return
			}
			in.f, in.fIdx, in.written = f, idx, 0
		}
		if in.written+uint64(len(data)) > in.entries[idx].size {
			return // more than announced
		}
		if _, err := in.f.Write(data); err == nil {
			in.written += uint64(len(data))
		}
	case msgBulkEnd:
		if len(m) < 5 {
			return
		}
		id := binary.LittleEndian.Uint32(m[1:])
		in := n.incoming[id]
		if in == nil {
			return
		}
		delete(n.incoming, id)
		if in.f != nil {
			in.f.Close()
		}
		if n.clip == nil {
			return
		}
		switch in.kind {
		case clipImage:
			n.clip.set(clipContent{kind: clipImage, dib: in.buf})
		case clipFiles:
			var tops []string
			seen := map[string]bool{}
			for _, e := range in.entries {
				top := strings.SplitN(e.name, "/", 2)[0]
				if !seen[top] {
					seen[top] = true
					tops = append(tops, filepath.Join(in.base, top))
				}
			}
			n.clip.set(clipContent{kind: clipFiles, files: tops})
		}
	}
}

// dropIncoming abandons half-received transfers (the link dropped).
func (n *node) dropIncoming() {
	for id, in := range n.incoming {
		if in.f != nil {
			in.f.Close()
		}
		delete(n.incoming, id)
	}
}
