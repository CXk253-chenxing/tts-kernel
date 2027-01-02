package engine

import (
	"bytes"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"testing"
)

func TestAssembleSegmentsToFile(t *testing.T) {
	dir := t.TempDir()
	parts := [][]byte{
		[]byte("hello "),
		{},
		[]byte("preallocated "),
		[]byte("world!"),
	}
	paths := make([]string, len(parts))
	for i, p := range parts {
		paths[i] = filepath.Join(dir, "seg"+string(rune('0'+i)))
		if err := os.WriteFile(paths[i], p, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	out := filepath.Join(dir, "out.bin")
	total, err := assembleSegmentsToFile(paths, out)
	if err != nil {
		t.Fatal(err)
	}
	want := bytes.Join(parts, nil)
	if total != int64(len(want)) {
		t.Fatalf("total=%d want %d", total, len(want))
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, want) {
		t.Fatalf("assembled content mismatch: %q", got)
	}
	fi, err := os.Stat(out)
	if err != nil || fi.Size() != total {
		t.Fatalf("output size=%v err=%v want %d", fi, err, total)
	}
}

func TestAssembleSegmentsConcurrentLarge(t *testing.T) {
	dir := t.TempDir()
	const segCount = 32
	const segSize = 128 << 10
	paths := make([]string, segCount)
	var want bytes.Buffer
	for i := 0; i < segCount; i++ {
		buf := make([]byte, segSize)
		for j := range buf {
			buf[j] = byte(i*31 + j*7)
		}
		paths[i] = filepath.Join(dir, fmt.Sprintf("seg-%d", i))
		if err := os.WriteFile(paths[i], buf, 0o644); err != nil {
			t.Fatal(err)
		}
		want.Write(buf)
	}
	out := filepath.Join(dir, "big.bin")
	total, err := assembleSegmentsToFile(paths, out)
	if err != nil {
		t.Fatal(err)
	}
	if total != int64(want.Len()) {
		t.Fatalf("total=%d want %d", total, want.Len())
	}
	got, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	if sha256.Sum256(got) != sha256.Sum256(want.Bytes()) {
		t.Fatal("concurrent assembly content mismatch")
	}
}

func TestAssembleSegmentsMissingRemovesOutput(t *testing.T) {
	dir := t.TempDir()
	paths := []string{filepath.Join(dir, "a"), filepath.Join(dir, "missing")}
	if err := os.WriteFile(paths[0], []byte("abc"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(dir, "out.bin")
	if _, err := assembleSegmentsToFile(paths, out); err == nil {
		t.Fatal("missing segment should fail")
	}
	if _, err := os.Stat(out); err == nil {
		t.Fatal("failed assembly should not leave output")
	}
}

func TestAssembleSegmentsRejectsEmptyAndDir(t *testing.T) {
	dir := t.TempDir()
	if _, err := assembleSegmentsToFile(nil, filepath.Join(dir, "x")); err == nil {
		t.Fatal("empty segment list should fail")
	}
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if _, err := assembleSegmentsToFile([]string{sub}, filepath.Join(dir, "y")); err == nil {
		t.Fatal("directory segment should fail")
	}
}
