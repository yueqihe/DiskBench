//go:build linux

package main

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
)

func TestAnonymousBenchmarkKeepsOriginalInodeWhenPathsAreReplaced(t *testing.T) {
	root := t.TempDir()
	dir := filepath.Join(root, "target")
	if err := os.Mkdir(dir, 0700); err != nil {
		t.Fatal(err)
	}
	name := filepath.Join(dir, ".diskbench-benchmark-"+newUUID())
	h, path, err := openRuntimeBenchmarkFile(name, false)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := os.Lstat(name); !os.IsNotExist(err) {
		t.Fatalf("named temporary file remains: %v", err)
	}
	want := []byte("pinned benchmark inode")
	if _, err := h.WriteAt(want, 0); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(dir, filepath.Join(root, "moved")); err != nil {
		t.Fatal(err)
	}
	personal := filepath.Join(root, "personal")
	if err := os.Mkdir(personal, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(personal, dir); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(name, []byte("personal file"), 0600); err != nil {
		t.Fatal(err)
	}
	actual, err := os.ReadFile(path)
	if err != nil || !bytes.Equal(actual, want) {
		t.Fatalf("descriptor redirected: %q %v", actual, err)
	}
	if err := cleanupBenchmarkFile(h, path); err != nil {
		t.Fatal(err)
	}
	actual, err = os.ReadFile(name)
	if err != nil || string(actual) != "personal file" {
		t.Fatal("cleanup removed a replacement file")
	}
	if err := h.Close(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatalf("closed inode still accessible: %v", err)
	}
}

func TestBenchmarkCanonicalPathRejectsSensitiveSymlink(t *testing.T) {
	link := filepath.Join(t.TempDir(), "disk")
	if err := os.Symlink("/etc", link); err != nil {
		t.Fatal(err)
	}
	if h, _, err := openRuntimeBenchmarkFile(filepath.Join(link, ".diskbench-audit-probe"), false); err == nil {
		h.Close()
		t.Fatal("sensitive canonical directory accepted")
	}
}

func TestBundledFioCanReadAnonymousBenchmarkDescriptor(t *testing.T) {
	executable := os.Getenv("DISKBENCH_TEST_FIO")
	if executable == "" {
		t.Skip("requires architecture-matched bundled fio in isolated Linux")
	}
	h, path, err := openRuntimeBenchmarkFile(filepath.Join(t.TempDir(), "sample"), false)
	if err != nil {
		t.Fatal(err)
	}
	defer h.Close()
	if _, err := h.WriteAt(make([]byte, 1024*1024), 0); err != nil {
		t.Fatal(err)
	}
	cmd := exec.Command(executable, "--name=anonymous-check", "--filename="+path, "--rw=read", "--bs=4k", "--size=1m", "--ioengine=sync", "--direct=0", "--allow_file_create=0", "--fallocate=none", "--thread=1", "--output-format=json")
	output, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("bundled fio rejected anonymous descriptor: %v %s", err, output)
	}
	transferred, _, err := fioCounters(output)
	if err != nil || transferred != 1024*1024 {
		t.Fatalf("anonymous I/O failed: bytes=%d error=%v output=%s", transferred, err, output)
	}
}
