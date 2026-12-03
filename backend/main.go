package main

import (
	"context"
	"fmt"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"
)

func main() {
	if len(os.Args) == 2 && os.Args[1] == "--supervise" {
		if err := runRootSupervisor(); err != nil {
			fmt.Fprintf(os.Stderr, "Disk Bench supervisor failed: %v\n", err)
			os.Exit(1)
		}
		return
	}
	if os.Geteuid() == 0 {
		fmt.Fprintln(os.Stderr, "Disk Bench Web must not run as root; use --supervise with an application user")
		os.Exit(1)
	}
	if err := hardenWebProcess(); err != nil {
		fmt.Fprintf(os.Stderr, "Disk Bench Web privilege setup failed: %v\n", err)
		os.Exit(1)
	}
	if len(os.Args) > 1 && !(len(os.Args) == 2 && os.Args[1] == "--web-pipe") {
		fmt.Fprintln(os.Stderr, "Unknown Disk Bench process mode")
		os.Exit(1)
	}
	prefix := envOr("GATEWAY_PREFIX", "/app/diskbench")
	socketPath := os.Getenv("SOCKET_PATH")
	port := envInt("PORT", 5050)
	localDev := os.Getenv("LOCAL_DEV") == "1"
	mockDev := localDev && os.Getenv("MOCK_DEV") == "1"

	exeDir, err := os.Executable()
	baseDir := "."
	if err == nil {
		baseDir = filepath.Dir(exeDir)
	}
	dataDir := resolveRuntimePath(os.Getenv("DATA_DIR"), filepath.Join(baseDir, "data"))
	publicDir := resolveRuntimePath(os.Getenv("FRONTEND_DIST"), filepath.Join(baseDir, "public"))

	var jobs jobsStore
	var options apiServerOptions
	if len(os.Args) == 2 {
		requests, responses := os.NewFile(3, "worker-requests"), os.NewFile(4, "worker-responses")
		for _, file := range []*os.File{requests, responses} {
			info, err := file.Stat()
			if err != nil || info.Mode()&os.ModeNamedPipe == 0 {
				fmt.Fprintln(os.Stderr, "Missing inherited worker pipe")
				os.Exit(1)
			}
		}
		client := newWorkerClient(responses, requests)
		options = remoteAPIOptions(client, prefix, publicDir, localDev)
		jobs = options.Jobs
	} else {
		jobs = newRuntimeJobs(dataDir, mockDev)
		options = apiServerOptions{Jobs: jobs, LocalDev: localDev, MockDev: mockDev, MockDisks: defaultMockDisks(), Prefix: prefix, PublicDir: publicDir}
	}
	handler := newAPIServer(options)
	server := &http.Server{Handler: handler}
	shutdown := func() {
		jobs.shutdown()
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = server.Shutdown(ctx)
		if socketPath != "" {
			_ = os.Remove(socketPath)
		}
	}
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM, syscall.SIGINT)
	go func() { <-sig; shutdown(); os.Exit(0) }()
	if socketPath != "" {
		_ = os.Remove(socketPath)
		listener, err := net.Listen("unix", socketPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Disk Bench listen failed: %v\n", err)
			os.Exit(1)
		}
		if err = os.Chmod(socketPath, 0o660); err != nil {
			_ = listener.Close()
			fmt.Fprintf(os.Stderr, "Socket permissions failed: %v\n", err)
			os.Exit(1)
		}
		fmt.Fprintf(os.Stdout, "Disk Bench Web uid=%d listening on %s\n", os.Geteuid(), socketPath)
		if err = server.Serve(listener); err != nil && err != http.ErrServerClosed {
			fmt.Fprintf(os.Stderr, "Disk Bench serve failed: %v\n", err)
			os.Exit(1)
		}
		return
	}
	addr := fmt.Sprintf("%s:%d", envOr("LISTEN_HOST", "127.0.0.1"), port)
	listener, err := net.Listen("tcp", addr)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Disk Bench listen failed: %v\n", err)
		os.Exit(1)
	}
	fmt.Printf("Disk Bench listening at http://%s%s\n", addr, prefix)
	if err = server.Serve(listener); err != nil && err != http.ErrServerClosed {
		fmt.Fprintf(os.Stderr, "Disk Bench serve failed: %v\n", err)
		os.Exit(1)
	}
}

func newRuntimeJobs(dataDir string, mockDev bool) *JobManager {
	return newRuntimeJobsWithLogger(dataDir, mockDev, nil)
}

func newRuntimeJobsWithLogger(dataDir string, mockDev bool, logger logger) *JobManager {
	mockDisks := defaultMockDisks()
	var resolveFn func(string) (*Disk, error)
	var resolveSpaceFn func(string) (*StorageSpace, error)
	if mockDev {
		mockSpaces := defaultMockSpaces(mockDisks)
		resolveFn = func(p string) (*Disk, error) {
			for i := range mockDisks {
				if mockDisks[i].Path == p {
					return &mockDisks[i], nil
				}
			}
			return nil, nil
		}
		resolveSpaceFn = func(p string) (*StorageSpace, error) {
			for i := range mockSpaces {
				if mockSpaces[i].Path == p {
					return &mockSpaces[i], nil
				}
			}
			return nil, nil
		}
	}
	return NewJobManager(dataDir, JobManagerOptions{Mock: mockDev, ResolveDisk: resolveFn, ResolveSpace: resolveSpaceFn, Logger: logger})
}
