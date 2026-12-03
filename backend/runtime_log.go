package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"sync"
)

const runtimeLogBytes = int64(5 * 1024 * 1024)
const runtimeLogBackups = 3

type rotatingLog struct {
	mu          sync.Mutex
	path        string
	file        *os.File
	size, limit int64
	backups     int
	closed      bool
}

func newRotatingLog(path string, limit int64, backups int) (*rotatingLog, error) {
	if limit < 1 || backups < 1 {
		return nil, errors.New("invalid log rotation limits")
	}
	l := &rotatingLog{path: path, limit: limit, backups: backups}
	if err := l.open(); err != nil {
		return nil, err
	}
	return l, nil
}

func (l *rotatingLog) open() error {
	if info, err := os.Lstat(l.path); err == nil {
		if !info.Mode().IsRegular() {
			return errors.New("invalid application log file")
		}
	} else if !os.IsNotExist(err) {
		return err
	}
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	if err := f.Chmod(0600); err != nil {
		f.Close()
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	l.file, l.size = f, info.Size()
	return nil
}

func (l *rotatingLog) rotate() error {
	for i := 1; i <= l.backups; i++ {
		if info, err := os.Lstat(l.path + "." + strconv.Itoa(i)); err == nil {
			if !info.Mode().IsRegular() {
				return errors.New("invalid rotated log file")
			}
		} else if !os.IsNotExist(err) {
			return err
		}
	}
	if err := l.file.Close(); err != nil {
		return err
	}
	l.file = nil
	for i := l.backups; i >= 1; i-- {
		from := l.path
		if i > 1 {
			from += "." + strconv.Itoa(i-1)
		}
		to := l.path + "." + strconv.Itoa(i)
		if err := os.Remove(to); err != nil && !os.IsNotExist(err) {
			return err
		}
		if err := os.Rename(from, to); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return l.open()
}

func (l *rotatingLog) Write(data []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return 0, os.ErrClosed
	}
	written := 0
	for len(data) > 0 {
		if l.file == nil {
			if err := l.open(); err != nil {
				return written, err
			}
		}
		if l.size >= l.limit {
			if err := l.rotate(); err != nil {
				return written, err
			}
		}
		n := min(len(data), int(l.limit-l.size))
		count, err := l.file.Write(data[:n])
		l.size += int64(count)
		written += count
		if err != nil {
			return written, err
		}
		if count != n {
			return written, io.ErrShortWrite
		}
		data = data[n:]
	}
	return written, nil
}

func (l *rotatingLog) Close() error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.closed = true
	if l.file != nil {
		return l.file.Close()
	}
	return nil
}

type writerLogger struct{ writer io.Writer }

func (l writerLogger) Errorf(format string, values ...interface{}) {
	_, _ = fmt.Fprintf(l.writer, "[diskbench] "+format+"\n", values...)
}
