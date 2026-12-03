package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestRuntimeLogRotationBoundsRetainedData(t *testing.T) {
	path := filepath.Join(t.TempDir(), "app.log")
	l, err := newRotatingLog(path, 8, 2)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := l.Write([]byte("0123456789abcdefghijklmnopqrstuv")); err != nil {
		t.Fatal(err)
	}
	if err := l.Close(); err != nil {
		t.Fatal(err)
	}
	var retained []byte
	for _, suffix := range []string{".2", ".1", ""} {
		data, err := os.ReadFile(path + suffix)
		if err != nil || len(data) > 8 {
			t.Fatalf("unbounded log %s %d %v", suffix, len(data), err)
		}
		retained = append(retained, data...)
	}
	if string(retained) != "89abcdefghijklmnopqrstuv" {
		t.Fatalf("wrong retained tail: %q", retained)
	}
}
