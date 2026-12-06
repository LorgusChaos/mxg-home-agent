package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestCopyTail(t *testing.T) {
	d := t.TempDir()
	src, local := filepath.Join(d, "src.csv"), filepath.Join(d, "local.csv")
	os.WriteFile(src, []byte("h\na\nb\nc"), 0644) // last line incomplete
	if _, err := copyTail(src, local, 7); err != nil {
		t.Fatal(err)
	}
	if b, _ := os.ReadFile(local); string(b) != "h\na\nb\n" {
		t.Fatalf("first copy %q", b)
	}
	os.WriteFile(src, []byte("h\na\nb\nc\nd\n"), 0644)
	copyTail(src, local, 10)
	if b, _ := os.ReadFile(local); string(b) != "h\na\nb\nc\nd\n" {
		t.Fatalf("append %q", b)
	}
	os.WriteFile(local, []byte("h\nX\n"), 0644) // diverged: start over
	copyTail(src, local, 10)
	copyTail(src, local, 10)
	if b, _ := os.ReadFile(local); string(b) != "h\na\nb\nc\nd\n" {
		t.Fatalf("repair %q", b)
	}
}
