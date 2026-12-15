package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestBulkBeginRoundTrip(t *testing.T) {
	in := []bulkEntry{{name: "Photos", dir: true}, {name: "Photos/a.jpg", size: 12345}, {name: "notes.txt", size: 0}}
	id, kind, out, err := decBulkBegin(encBulkBegin(7, clipFiles, in))
	if err != nil || id != 7 || kind != clipFiles || len(out) != len(in) {
		t.Fatalf("got %d %d %v %v", id, kind, out, err)
	}
	for i := range in {
		if in[i] != out[i] {
			t.Fatalf("entry %d: %+v != %+v", i, out[i], in[i])
		}
	}
}

func TestSafeRel(t *testing.T) {
	for _, bad := range []string{"", "..", "a/../../b", "/etc", `C:\x`, `a\b`, "a//b", "./a"} {
		if _, ok := safeRel(bad); ok {
			t.Errorf("%q should be refused", bad)
		}
	}
	if p, ok := safeRel("Photos/2026/a.jpg"); !ok || p != filepath.FromSlash("Photos/2026/a.jpg") {
		t.Errorf("good path refused: %q", p)
	}
}

func TestReceiveFiles(t *testing.T) {
	n := &node{recvDir: t.TempDir(), incoming: map[uint32]*incoming{}}
	entries := []bulkEntry{{name: "dir", dir: true}, {name: "dir/x.txt", size: 5}, {name: "y.txt", size: 3}}
	n.handleBulk(encBulkBegin(1, clipFiles, entries))
	n.handleBulk(encBulkData(1, 1, []byte("hel")))
	n.handleBulk(encBulkData(1, 1, []byte("lo")))
	n.handleBulk(encBulkData(1, 2, []byte("abc")))
	n.handleBulk(encBulkData(1, 2, []byte("overflow"))) // more than announced: ignored
	in := n.incoming[1]
	n.handleBulk(encBulkEnd(1)) // n.clip is nil: files are written, clipboard untouched
	for name, want := range map[string]string{"dir/x.txt": "hello", "y.txt": "abc"} {
		got, err := os.ReadFile(filepath.Join(in.base, filepath.FromSlash(name)))
		if err != nil || string(got) != want {
			t.Errorf("%s: %q %v", name, got, err)
		}
	}
}
