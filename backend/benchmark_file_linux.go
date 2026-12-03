//go:build linux

package main

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"syscall"
)

// Walk the canonical path through directory descriptors. O_NOFOLLOW on every
// component prevents a renamed directory/symlink from redirecting file I/O.
func openBenchmarkDirectory(path string) (*os.File, error) {
	canonical, err := filepath.EvalSymlinks(path)
	if err != nil || !filepath.IsAbs(canonical) || !safeStorageMountPath(canonical) {
		return nil, errors.New("测速目录无效或无法核对真实路径")
	}
	fd, err := syscall.Open("/", syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	for _, part := range strings.Split(strings.TrimPrefix(canonical, "/"), "/") {
		next, openErr := syscall.Openat(fd, part, syscall.O_RDONLY|syscall.O_DIRECTORY|syscall.O_NOFOLLOW|syscall.O_CLOEXEC, 0)
		_ = syscall.Close(fd)
		if openErr != nil {
			return nil, openErr
		}
		fd = next
	}
	dir := os.NewFile(uintptr(fd), canonical)
	pinned, err := dir.Stat()
	current, statErr := os.Stat(path)
	resolved, resolveErr := filepath.EvalSymlinks(path)
	if err != nil || statErr != nil || resolveErr != nil || resolved != canonical || !os.SameFile(pinned, current) {
		dir.Close()
		return nil, errors.New("测速目录在核对过程中发生变化")
	}
	return dir, nil
}

type anonymousBenchmarkFile struct{ *os.File }

func (f *anonymousBenchmarkFile) benchmarkPath() string {
	return fmt.Sprintf("/proc/%d/fd/%d", os.Getpid(), f.Fd())
}
func (*anonymousBenchmarkFile) cleanup() error { return nil }

func openRuntimeBenchmarkFile(path string, directIO bool) (WriteHandle, string, error) {
	dir, err := openBenchmarkDirectory(filepath.Dir(path))
	if err != nil {
		return nil, "", err
	}
	defer dir.Close()
	name := filepath.Base(path)
	flags := syscall.O_CREAT | syscall.O_EXCL | syscall.O_RDWR | syscall.O_NOFOLLOW | syscall.O_CLOEXEC
	if directIO {
		flags |= syscall.O_DIRECT
	}
	fd, err := syscall.Openat(int(dir.Fd()), name, flags, 0600)
	if err != nil {
		return nil, "", err
	}
	f := &anonymousBenchmarkFile{os.NewFile(uintptr(fd), path)}
	// fio reopens the already pinned inode through procfs. There is no named
	// file to swap and the kernel releases it even after SIGKILL or a reboot.
	if err := syscall.Unlinkat(int(dir.Fd()), name); err != nil {
		f.Close()
		return nil, "", err
	}
	return f, f.benchmarkPath(), nil
}

func filesystemFreeBytes(path string) (int64, error) {
	var stat syscall.Statfs_t
	if err := syscall.Statfs(path, &stat); err != nil {
		return 0, err
	}
	return int64(stat.Bavail) * int64(stat.Bsize), nil
}
