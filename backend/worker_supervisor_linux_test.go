//go:build linux

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"time"
)

// Run against a separately built production binary in the isolated Linux
// packaging environment. All disk operations remain mocked; no device I/O.
func TestSupervisorUsesNonRootWebAndNoRootListener(t *testing.T) {
	binaryPath := os.Getenv("DISKBENCH_INTEGRATION_BINARY")
	if binaryPath == "" || os.Geteuid() != 0 {
		t.Skip("requires root in an isolated Linux test environment and DISKBENCH_INTEGRATION_BINARY")
	}
	account, err := user.Lookup("nobody")
	if err != nil {
		t.Fatal(err)
	}
	uid, _ := strconv.Atoi(account.Uid)
	gid, _ := strconv.Atoi(account.Gid)
	root, err := os.MkdirTemp("/tmp", "diskbench-privsep-test-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	if err = os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	server := filepath.Join(root, "server")
	public := filepath.Join(server, "public")
	if err = os.MkdirAll(public, 0755); err != nil {
		t.Fatal(err)
	}
	binaryData, err := os.ReadFile(binaryPath)
	if err != nil {
		t.Fatal(err)
	}
	executable := filepath.Join(server, "diskbench")
	if err = os.WriteFile(executable, binaryData, 0755); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(public, "index.html"), []byte("ordinary application Web"), 0644); err != nil {
		t.Fatal(err)
	}
	dataDir := filepath.Join(root, "data")
	socketPath := filepath.Join(root, "app.sock")
	logFile, err := os.Create(filepath.Join(root, "test.log"))
	if err != nil {
		t.Fatal(err)
	}
	defer logFile.Close()
	cmd := exec.Command(executable, "--supervise")
	cmd.Env = append(os.Environ(), "LOCAL_DEV=1", "MOCK_DEV=1", "DISKBENCH_ROTATE_LOG=1", "DISKBENCH_WEB_USER=nobody", "SOCKET_PATH="+socketPath, "DATA_DIR="+dataDir, "FRONTEND_DIST="+public)
	cmd.Stdout, cmd.Stderr = logFile, logFile
	if err = cmd.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	stopped := false
	stop := func() {
		if stopped {
			return
		}
		stopped = true
		_ = cmd.Process.Signal(syscall.SIGTERM)
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("supervisor exit: %v", err)
			}
		case <-time.After(12 * time.Second):
			_ = cmd.Process.Kill()
			<-done
			t.Error("supervisor shutdown timed out")
		}
	}
	defer stop()
	transport := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, "unix", socketPath)
	}}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, Timeout: 5 * time.Second}
	request := func(method, route, body string) (int, []byte, error) {
		req, _ := http.NewRequest(method, "http://app"+route, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("X-Requested-With", "DiskBench")
		response, err := client.Do(req)
		if err != nil {
			return 0, nil, err
		}
		defer response.Body.Close()
		data, err := io.ReadAll(response.Body)
		return response.StatusCode, data, err
	}
	ready := false
	for deadline := time.Now().Add(6 * time.Second); time.Now().Before(deadline); {
		status, data, err := request("GET", "/app/diskbench/", "")
		if err == nil && status == 200 && string(data) == "ordinary application Web" {
			ready = true
			break
		}
		time.Sleep(20 * time.Millisecond)
	}
	if !ready {
		log, _ := os.ReadFile(logFile.Name())
		t.Fatalf("non-root Web did not become ready: %s", log)
	}
	children, err := os.ReadFile(fmt.Sprintf("/proc/%d/task/%d/children", cmd.Process.Pid, cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	var childPID int
	for _, value := range strings.Fields(string(children)) {
		pid, _ := strconv.Atoi(value)
		args, _ := os.ReadFile(fmt.Sprintf("/proc/%d/cmdline", pid))
		if bytes.Contains(args, []byte("--web-pipe")) {
			childPID = pid
			break
		}
	}
	if childPID == 0 {
		t.Fatal("missing dedicated Web child")
	}
	if info, err := os.Stat(filepath.Join(dataDir, "app.log")); err != nil || info.Mode().Perm() != 0600 {
		t.Fatalf("private rotating log unavailable: %v", err)
	}
	status, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", childPID))
	if err != nil {
		t.Fatal(err)
	}
	for _, wanted := range []string{fmt.Sprintf("Uid:\t%d\t%d\t%d\t%d", uid, uid, uid, uid), fmt.Sprintf("Gid:\t%d\t%d\t%d\t%d", gid, gid, gid, gid), "CapEff:\t0000000000000000", "CapPrm:\t0000000000000000", "CapAmb:\t0000000000000000", "NoNewPrivs:\t1"} {
		if !strings.Contains(string(status), wanted) {
			t.Fatalf("Web credentials missing %q: %s", wanted, status)
		}
	}
	info, err := os.Stat(socketPath)
	if err != nil {
		t.Fatal(err)
	}
	if info.Sys().(*syscall.Stat_t).Uid != uint32(uid) {
		t.Fatal("Unix socket is not owned by the application user")
	}
	fds, err := os.ReadDir(fmt.Sprintf("/proc/%d/fd", cmd.Process.Pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, fd := range fds {
		target, _ := os.Readlink(fmt.Sprintf("/proc/%d/fd/%s", cmd.Process.Pid, fd.Name()))
		if strings.HasPrefix(target, "socket:") {
			t.Fatal("root supervisor holds a network/Unix socket", target)
		}
	}
	probe := exec.Command("/bin/sh", "-c", `test ! -w "$1" && test ! -r "$2"`, "permission-probe", executable, dataDir)
	probe.SysProcAttr = &syscall.SysProcAttr{Credential: &syscall.Credential{Uid: uint32(uid), Gid: uint32(gid), Groups: []uint32{}}}
	if err = probe.Run(); err != nil {
		t.Fatal("Web account can write the engine or read private task data", err)
	}
	code, data, err := request("GET", "/api/disks", "")
	if err != nil || code != 200 || !bytes.Contains(data, []byte("emmcHealth")) {
		t.Fatalf("inventory through unprivileged Web: %d %s %v", code, data, err)
	}
	code, data, err = request("POST", "/api/jobs", `{"type":"scan","device":"/dev/sda"}`)
	if err != nil || code != 202 {
		t.Fatalf("create through pipe: %d %s %v", code, data, err)
	}
	var created struct {
		Job struct {
			ID string `json:"id"`
		} `json:"job"`
	}
	if json.Unmarshal(data, &created) != nil || created.Job.ID == "" {
		t.Fatal("missing created job")
	}
	code, data, err = request("POST", "/api/jobs/"+created.Job.ID+"/cancel", `{}`)
	if err != nil || code != 200 {
		t.Fatalf("cancel through pipe: %d %s %v", code, data, err)
	}
	stop()
	if _, err = os.Stat(filepath.Join(dataDir, "jobs", created.Job.ID+".json")); err != nil {
		t.Fatal("history lost on separated-process shutdown", err)
	}
	refusal := exec.Command(executable)
	refusal.Env = append(os.Environ(), "LOCAL_DEV=0", "SOCKET_PATH="+filepath.Join(root, "root-refusal.sock"))
	output, err := refusal.CombinedOutput()
	if err == nil || !bytes.Contains(output, []byte("must not run as root")) {
		t.Fatalf("root Web startup was not refused: %v %s", err, output)
	}
	if _, err = os.Stat(filepath.Join(root, "root-refusal.sock")); !os.IsNotExist(err) {
		t.Fatal("root startup created a listener")
	}
	t.Logf("Verified supervisor uid=0 has no sockets; Web uid/gid=%d/%d, CapEff=0, NoNewPrivs=1; inventory, task cancellation and retained history passed", uid, gid)
}

func TestLifecycleChecksRealSupervisorReadinessAndFailure(t *testing.T) {
	binary := os.Getenv("DISKBENCH_INTEGRATION_BINARY")
	mainScript := os.Getenv("DISKBENCH_LIFECYCLE_MAIN")
	if binary == "" || mainScript == "" || os.Geteuid() != 0 {
		t.Skip("requires isolated Linux production binary and lifecycle script")
	}
	root, err := os.MkdirTemp("/tmp", "diskbench-lifecycle-native-")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { os.RemoveAll(root) })
	if err := os.Chmod(root, 0755); err != nil {
		t.Fatal(err)
	}
	app := filepath.Join(root, "app")
	if err := os.MkdirAll(filepath.Join(app, "server"), 0755); err != nil {
		t.Fatal(err)
	}
	data, err := os.ReadFile(binary)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(app, "server/diskbench"), data, 0755); err != nil {
		t.Fatal(err)
	}
	varDir := filepath.Join(root, "data")
	errorFile := filepath.Join(root, "error.txt")
	run := func(command, user string) ([]byte, error) {
		ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
		defer cancel()
		cmd := exec.CommandContext(ctx, "/bin/sh", mainScript, command)
		cmd.Env = append(os.Environ(), "TRIM_PKGVAR="+varDir, "TRIM_APPDEST="+app, "TRIM_USERNAME="+user, "TRIM_TEMP_LOGFILE="+errorFile)
		return cmd.CombinedOutput()
	}
	output, err := run("start", "diskbench-nonexistent-test-user")
	if err == nil {
		t.Fatalf("failed supervisor reported success: %s", output)
	}
	if _, err := os.Stat(filepath.Join(varDir, "app.pid")); !os.IsNotExist(err) {
		t.Fatal("failed startup retained PID")
	}
	message, err := os.ReadFile(errorFile)
	if err != nil || !bytes.Contains(message, []byte("启动失败")) {
		t.Fatalf("missing readable startup error: %s %v", message, err)
	}
	output, err = run("start", "nobody")
	defer run("stop", "nobody")
	if err != nil {
		t.Fatalf("normal startup failed: %s %v", output, err)
	}
	if info, err := os.Stat(filepath.Join(app, "app.sock")); err != nil || info.Mode()&os.ModeSocket == 0 {
		t.Fatalf("startup returned before socket ready: %v", err)
	}
	if output, err := run("status", "nobody"); err != nil {
		t.Fatalf("running process not recognized: %s %v", output, err)
	}
	if output, err := run("stop", "nobody"); err != nil {
		t.Fatalf("stop failed: %s %v", output, err)
	}
	if _, err := run("status", "nobody"); err == nil {
		t.Fatal("stopped application reported running")
	}
}
