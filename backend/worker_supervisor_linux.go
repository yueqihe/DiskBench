//go:build linux

package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"os/signal"
	"os/user"
	"path/filepath"
	"runtime"
	"strconv"
	"syscall"
	"time"
)

func hardenWebProcess() error {
	// No setuid executable or file capability may give this Web process (or
	// anything it starts) privileges again after credentials are dropped.
	_, _, errno := syscall.RawSyscall6(syscall.SYS_PRCTL, 38, 1, 0, 0, 0, 0) // PR_SET_NO_NEW_PRIVS
	if errno != 0 {
		return errno
	}
	return nil
}

func prepareWebDirectory(socketPath string, uid, gid int) (string, error) {
	dir := filepath.Join(filepath.Dir(socketPath), ".web-run")
	if info, err := os.Lstat(dir); err == nil {
		if !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("invalid Web runtime directory")
		}
	} else if !os.IsNotExist(err) {
		return "", err
	} else if err = os.Mkdir(dir, 0750); err != nil {
		return "", err
	}
	if err := os.Chown(dir, uid, gid); err != nil {
		return "", err
	}
	if err := os.Chmod(dir, 0750); err != nil {
		return "", err
	}
	internal := filepath.Join(dir, "app.sock")
	if err := os.Remove(internal); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Remove(socketPath); err != nil && !os.IsNotExist(err) {
		return "", err
	}
	if err := os.Symlink(internal, socketPath); err != nil {
		return "", err
	}
	return internal, nil
}

func runRootSupervisor() error {
	if os.Geteuid() != 0 {
		return errors.New("device supervisor must be started by the root lifecycle script")
	}
	// Pdeathsig follows the creating Linux thread. Keep that thread alive for
	// the entire supervisor lifetime rather than relying on Go's scheduling.
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	account, err := user.Lookup(envOr("DISKBENCH_WEB_USER", envOr("TRIM_USERNAME", "diskbench")))
	if err != nil {
		return fmt.Errorf("application user lookup: %w", err)
	}
	uid, err := strconv.Atoi(account.Uid)
	if err != nil || uid <= 0 {
		return errors.New("Web user must have a nonzero UID")
	}
	gid, err := strconv.Atoi(account.Gid)
	if err != nil || gid <= 0 {
		return errors.New("Web group must have a nonzero GID")
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	exe, err = filepath.EvalSymlinks(exe)
	if err != nil {
		return err
	}
	baseDir := filepath.Dir(exe)
	// The root engine must never execute a file writable by its Web child.
	for _, name := range []string{baseDir, exe, filepath.Join(baseDir, "bin"), filepath.Join(baseDir, "lib")} {
		info, err := os.Stat(name)
		if os.IsNotExist(err) && (filepath.Base(name) == "bin" || filepath.Base(name) == "lib") {
			continue
		}
		if err != nil {
			return err
		}
		stat, ok := info.Sys().(*syscall.Stat_t)
		if !ok || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 {
			return fmt.Errorf("unsafe privileged program path: %s", name)
		}
		if info.IsDir() && name != baseDir {
			if err := filepath.WalkDir(name, func(path string, entry os.DirEntry, walkErr error) error {
				if walkErr != nil {
					return walkErr
				}
				if entry.Type()&os.ModeSymlink != 0 {
					return fmt.Errorf("symlink in privileged runtime: %s", path)
				}
				info, err := entry.Info()
				if err != nil {
					return err
				}
				stat, ok := info.Sys().(*syscall.Stat_t)
				if !ok || stat.Uid != 0 || info.Mode().Perm()&0022 != 0 {
					return fmt.Errorf("unsafe privileged runtime file: %s", path)
				}
				return nil
			}); err != nil {
				return err
			}
		}
	}
	socketPath := os.Getenv("SOCKET_PATH")
	if !filepath.IsAbs(socketPath) {
		return errors.New("supervised mode requires an absolute application socket path")
	}
	internalSocket, err := prepareWebDirectory(socketPath, uid, gid)
	if err != nil {
		return err
	}
	defer os.Remove(socketPath)
	defer os.Remove(internalSocket)
	dataDir := resolveRuntimePath(os.Getenv("DATA_DIR"), filepath.Join(baseDir, "data"))
	if err = os.MkdirAll(dataDir, 0700); err != nil {
		return err
	}
	if err = os.Chown(dataDir, 0, 0); err != nil {
		return err
	}
	if err = os.Chmod(dataDir, 0700); err != nil {
		return err
	}
	var logWriter io.Writer = os.Stderr
	if os.Getenv("DISKBENCH_ROTATE_LOG") == "1" {
		log, err := newRotatingLog(filepath.Join(dataDir, "app.log"), runtimeLogBytes, runtimeLogBackups)
		if err != nil {
			return fmt.Errorf("应用日志初始化失败：%w", err)
		}
		defer log.Close()
		logWriter = log
	}
	requestRead, requestWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer requestRead.Close()
	defer requestWrite.Close()
	responseRead, responseWrite, err := os.Pipe()
	if err != nil {
		return err
	}
	defer responseRead.Close()
	defer responseWrite.Close()
	child := exec.Command(exe, "--web-pipe")
	child.Dir = baseDir
	child.Env = []string{
		"PATH=/usr/bin:/bin", "LOCAL_DEV=" + envOr("LOCAL_DEV", "0"),
		"GATEWAY_PREFIX=" + envOr("GATEWAY_PREFIX", "/app/diskbench"),
		"SOCKET_PATH=" + internalSocket,
		"FRONTEND_DIST=" + resolveRuntimePath(os.Getenv("FRONTEND_DIST"), filepath.Join(baseDir, "public")),
		"LANG=" + envOr("LANG", "C.UTF-8"), "TZ=" + envOr("TZ", "Asia/Shanghai"),
	}
	child.ExtraFiles = []*os.File{requestWrite, responseRead}
	child.Stdout, child.Stderr = logWriter, logWriter
	child.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{}}, Pdeathsig: syscall.SIGTERM, Setpgid: true}
	mock := os.Getenv("LOCAL_DEV") == "1" && os.Getenv("MOCK_DEV") == "1"
	jobs := newRuntimeJobsWithLogger(dataDir, mock, writerLogger{logWriter})
	defer jobs.shutdown()
	if err = child.Start(); err != nil {
		return err
	}
	_ = requestWrite.Close()
	_ = responseRead.Close()
	fmt.Fprintf(logWriter, "Disk Bench device supervisor uid=0; Web child pid=%d uid=%d gid=%d\n", child.Process.Pid, uid, gid)
	workerDone := make(chan error, 1)
	go func() {
		workerDone <- serveWorker(requestRead, responseWrite, newWorkerService(jobs, mock, defaultMockDisks()))
	}()
	childDone := make(chan error, 1)
	go func() { childDone <- child.Wait() }()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, syscall.SIGTERM, syscall.SIGINT)
	defer signal.Stop(signals)
	childExited := false
	var result error
	select {
	case <-signals:
	case result = <-childDone:
		childExited = true
	case result = <-workerDone:
	}
	jobs.shutdown()
	_ = requestRead.Close()
	_ = responseWrite.Close()
	if !childExited {
		_ = child.Process.Signal(syscall.SIGTERM)
		select {
		case <-childDone:
		case <-time.After(8 * time.Second):
			_ = child.Process.Kill()
			<-childDone
		}
	}
	return result
}
