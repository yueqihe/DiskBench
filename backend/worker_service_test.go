package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"io"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"
)

func workerFixture(t *testing.T, manager *JobManager) (*workerClient, *workerService) {
	t.Helper()
	requestRead, requestWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	responseRead, responseWrite, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	service := newWorkerService(manager, true, []Disk{*testDisk()})
	done := make(chan error, 1)
	go func() { done <- serveWorker(requestRead, responseWrite, service); responseWrite.Close() }()
	client := newWorkerClient(responseRead, requestWrite)
	t.Cleanup(func() {
		client.close()
		requestRead.Close()
		responseWrite.Close()
		select {
		case <-done:
		case <-time.After(3 * time.Second):
			t.Error("worker did not stop after its private pipe closed")
		}
	})
	return client, service
}

func requireWorkerCode(t *testing.T, err error, code string) {
	t.Helper()
	var e *jobError
	if !errors.As(err, &e) || e.apiCode != code {
		t.Fatalf("wanted %s, got %v", code, err)
	}
}

func TestWorkerPreservesWebAPIHistoryProgressAndReportExports(t *testing.T) {
	manager := newTestManager(t, JobManagerOptions{Mock: true})
	client, _ := workerFixture(t, manager)
	options := remoteAPIOptions(client, "/app/diskbench", t.TempDir(), true)
	web := httptest.NewServer(newAPIServer(options))
	defer web.Close()
	status, body := doRequest(web, "GET", "/api/disks", "", nil)
	if status != 200 || len(body["disks"].([]interface{})) != 1 {
		t.Fatalf("inventory: %d %+v", status, body)
	}
	status, body = doRequest(web, "GET", "/api/disks/smart?device=/dev/sda", "", nil)
	if status != 200 || body["smart"].(map[string]interface{})["mock"] != true {
		t.Fatalf("SMART: %d %+v", status, body)
	}
	status, body = doRequest(web, "GET", "/api/health", "", nil)
	if status != 200 || body["capabilities"].(map[string]interface{})["scan"] != true {
		t.Fatalf("capabilities: %d %+v", status, body)
	}
	status, body = doRequest(web, "POST", "/api/jobs", `{"type":"scan","device":"/dev/sda","scanMode":"quick","scanDeepLocate":false}`, createHeaders)
	if status != 202 {
		t.Fatalf("create: %d %+v", status, body)
	}
	id := body["job"].(map[string]interface{})["id"].(string)
	waitForStatus(t, manager, id, "completed", 5*time.Second)
	for _, route := range []string{"/api/jobs?summary=1", "/api/jobs?active=1&include=" + id, "/api/jobs/" + id, "/api/jobs/" + id + "/scan-progress?after=0", "/api/jobs/" + id + "/scan-issues?limit=50", "/api/jobs/" + id + "/scan-issues?view=ranges&limit=50"} {
		status, body = doRequest(web, "GET", route, "", nil)
		if status != 200 {
			t.Fatalf("%s: %d %+v", route, status, body)
		}
	}
	remote := options.Jobs.(*remoteJobs)
	jsonStream, err := remote.prepareScanReport(id)
	if err != nil {
		t.Fatal(err)
	}
	var data bytes.Buffer
	if err = jsonStream(&data); err != nil {
		t.Fatal(err)
	}
	var report map[string]interface{}
	if json.Unmarshal(data.Bytes(), &report) != nil || report["reportVersion"] != float64(2) {
		t.Fatal("invalid streamed JSON report")
	}
	htmlStream, name, err := remote.prepareScanHTMLReport(id)
	if err != nil {
		t.Fatal(err)
	}
	data.Reset()
	if err = htmlStream(&data); err != nil {
		t.Fatal(err)
	}
	if !strings.HasSuffix(name, ".html") || !strings.Contains(data.String(), "Test disk") {
		t.Fatal("HTML report content or filename lost")
	}
	status, body = doRequest(web, "DELETE", "/api/jobs/"+id, "", createHeaders)
	if status != 200 || manager.get(id) != nil {
		t.Fatalf("remove: %d %+v", status, body)
	}
}

func TestWorkerRetainsParallelScansAndIndependentCancellation(t *testing.T) {
	manager, handles := multiScanFixture(t)
	client, _ := workerFixture(t, manager)
	remote := &remoteJobs{client: client}
	first, err := remote.create("scan", "/dev/sda", map[string]interface{}{"scanMode": "full", "scanDeepLocate": true})
	if err != nil {
		t.Fatal(err)
	}
	second, err := remote.create("scan", "/dev/sdb", map[string]interface{}{"scanMode": "full"})
	if err != nil {
		t.Fatal(err)
	}
	for _, device := range []string{"/dev/sda", "/dev/sdb"} {
		select {
		case <-handles[device].started:
		case <-time.After(3 * time.Second):
			t.Fatal("scan did not start", device)
		}
	}
	if _, err = remote.cancel(first.ID); err != nil {
		t.Fatal(err)
	}
	if manager.get(second.ID).Status != "running" {
		t.Fatal("cancelled the other disk's scan")
	}
	close(handles["/dev/sda"].releaseRead)
	close(handles["/dev/sda"].releaseClose)
	waitForStatus(t, manager, first.ID, "cancelled", 3*time.Second)
	if _, err = remote.scanProgress(second.ID, 0); err != nil {
		t.Fatal(err)
	}
}

func TestWorkerRefusesGenericCommandsPathsAndUnconfirmedWrites(t *testing.T) {
	manager := newTestManager(t, JobManagerOptions{ResolveDisk: func(path string) (*Disk, error) {
		if path != "/dev/sda" {
			return nil, nil
		}
		return testDisk(), nil
	}})
	client, service := workerFixture(t, manager)
	service.mock = false
	service.listDisks = func(func(string) string) ([]Disk, error) { return []Disk{*testDisk()}, nil }
	service.smart = func(Disk, func(string) string, smartExecutor) (SmartReport, error) {
		t.Fatal("invalid SMART request reached device control")
		return SmartReport{}, nil
	}
	for _, tc := range []struct {
		request workerRequest
		code    string
	}{
		{workerRequest{Operation: "exec", Device: "/bin/sh"}, "OPERATION_NOT_ALLOWED"},
		{workerRequest{Operation: "smart", Device: "/etc/shadow"}, "INVALID_ARGUMENT"},
		{workerRequest{Operation: "smart", Device: "/dev/does-not-exist"}, "DISK_NOT_FOUND"},
		{workerRequest{Operation: "jobs.remove", JobID: "../../etc/passwd"}, "INVALID_ARGUMENT"},
		{workerRequest{Operation: "jobs.create", Body: map[string]interface{}{"type": "scan", "device": "/dev/sda", "command": "sh"}}, "INVALID_ARGUMENT"},
		{workerRequest{Operation: "jobs.create", Body: map[string]interface{}{"type": "scan", "device": "/etc/shadow"}}, "DISK_NOT_FOUND"},
		{workerRequest{Operation: "jobs.create", Body: map[string]interface{}{"type": "speed", "device": "/dev/sda", "speedTarget": "raw", "speedOperation": "write"}}, "RAW_SPEED_CONFIRMATION_REQUIRED"},
		{workerRequest{Operation: "jobs.create", Body: map[string]interface{}{"type": "scan", "device": "/dev/sda", "scanRepair": true}}, "SCAN_REPAIR_CONFIRMATION_REQUIRED"},
	} {
		var result interface{}
		requireWorkerCode(t, client.call(tc.request, &result), tc.code)
	}
}

func TestWorkerSlowReportDoesNotBlockOtherCallsAndCanBeAborted(t *testing.T) {
	manager := newTestManager(t, JobManagerOptions{Mock: true})
	client, _ := workerFixture(t, manager)
	job, err := manager.create("scan", "/dev/sda", map[string]interface{}{})
	if err != nil {
		t.Fatal(err)
	}
	waitForStatus(t, manager, job.ID, "completed", 5*time.Second)
	manager.mu.Lock()
	manager.jobs[job.ID].Log = []string{strings.Repeat("streamed report ", 700000)}
	manager.mu.Unlock()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	stream, err := client.stream(ctx, workerRequest{Operation: "report.json", JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	// Deliberately do not read the report. Flow-control credits must isolate it
	// from progress polling/cancellation on the same inherited pipe pair.
	var result map[string]interface{}
	if err = client.call(workerRequest{Operation: "capabilities"}, &result); err != nil {
		t.Fatal(err)
	}
	count, err := io.Copy(io.Discard, stream)
	if err != nil || count < 10*1024*1024 {
		t.Fatalf("large report: %d bytes, %v", count, err)
	}
	stream.Close()
	stream, err = client.stream(ctx, workerRequest{Operation: "report.json", JobID: job.ID})
	if err != nil {
		t.Fatal(err)
	}
	stream.Close()
	if err = client.call(workerRequest{Operation: "capabilities"}, &result); err != nil {
		t.Fatal("report abort broke worker", err)
	}
}

func TestWorkerProtocolRejectsOversizeAndUnknownEnvelopeFields(t *testing.T) {
	var b bytes.Buffer
	_ = binary.Write(&b, binary.BigEndian, uint32(workerRequestLimit+1))
	if _, err := readWorkerRequest(&b); err == nil {
		t.Fatal("oversized request accepted")
	}
	data := []byte(`{"id":1,"operation":"capabilities","executable":"sh"}`)
	b.Reset()
	_ = binary.Write(&b, binary.BigEndian, uint32(len(data)))
	b.Write(data)
	if _, err := readWorkerRequest(&b); err == nil {
		t.Fatal("unknown envelope field accepted")
	}
}

func TestWorkerKeepsFileSpeedOptionsAndAdminAuthentication(t *testing.T) {
	manager := newTestManager(t, JobManagerOptions{Mock: true, ResolveSpace: func(string) (*StorageSpace, error) { return testSpace(), nil }})
	client, _ := workerFixture(t, manager)
	remote := &remoteJobs{client: client}
	job, err := remote.create("speed", "/vol1", map[string]interface{}{
		"speedTarget": "filesystem", "sampleMiB": 16, "speedRuns": 1,
		"speedOperation": "read", "speedPattern": "sequential", "speedIOEngine": "io_uring",
		"speedQueueDepth": 8, "speedThreads": 1, "speedDirectIO": true, "speedTrim": true,
	})
	if err != nil {
		t.Fatal(err)
	}
	done := waitForStatus(t, manager, job.ID, "completed", 5*time.Second)
	if done.StorageSpace == nil || done.Options.SpeedTrim == nil || !*done.Options.SpeedTrim || len(done.Result.(*SpeedResult).Benchmarks) == 0 {
		t.Fatal("file speed/TRIM options or results lost")
	}
	options := remoteAPIOptions(client, "/app/diskbench", t.TempDir(), false)
	web := httptest.NewServer(newAPIServer(options))
	defer web.Close()
	status, body := doRequest(web, "GET", "/api/disks", "", nil)
	assertAPIError(t, status, body, 403, "ADMIN_REQUIRED")
	status, body = doRequest(web, "GET", "/api/disks", "", map[string]string{"X-Trim-Isadmin": "true"})
	if status != 200 {
		t.Fatalf("NAS admin request failed: %d %+v", status, body)
	}
}

func TestWorkerPreservesResumeAndRecordedRepair(t *testing.T) {
	t.Run("resume", func(t *testing.T) {
		manager := newTestManager(t, JobManagerOptions{Mock: true})
		source := resumeFixture(t, manager, "full", 500, 3)
		client, _ := workerFixture(t, manager)
		remote := &remoteJobs{client: client}
		job, err := remote.create("scan", source.Device, map[string]interface{}{"resumeFrom": source.ID, "scanMode": "quick"})
		if err != nil {
			t.Fatal(err)
		}
		done := waitForStatus(t, manager, job.ID, "completed", 5*time.Second)
		if done.ResumeFrom != source.ID || *done.Options.ScanMode != "full" || done.Result.(*ScanResult).Stats.SavedIssueCount != 3 {
			t.Fatal("scan lineage/options/journal lost across pipe")
		}
	})
	t.Run("recorded repair", func(t *testing.T) {
		data := bytes.Repeat([]byte{0x51}, 16384)
		handle := &memoryRepairHandle{data: append([]byte(nil), data...)}
		manager, source, disk := recordedRepairFixture(t, func(string) (RepairHandle, error) { return handle, nil })
		client, _ := workerFixture(t, manager)
		remote := &remoteJobs{client: client}
		job, err := remote.create("scan", disk.Path, recordedRepairOptions(source, disk))
		if err != nil {
			t.Fatal(err)
		}
		done := waitForStatus(t, manager, job.ID, "completed", 3*time.Second)
		if handle.writes.Load() != 2 || done.Result.(*ScanResult).Stats.Repair.Verified != 2 || !bytes.Equal(handle.data, data) {
			t.Fatal("recorded repair lost writeback verification or original bytes")
		}
	})
}

func TestWorkerKeepsOptInNVMeSelfTestInDeviceEngine(t *testing.T) {
	disk := testDisk()
	disk.Path = "/dev/nvme0n1"
	disk.Name = "nvme0n1"
	disk.Transport = "nvme"
	disk.Size = 16 * 1024 * 1024
	handle := &fakeNVMeSelfTester{logs: [][]byte{selfTestFixture(0, 0, 0, 0, 0), selfTestFixture(2, 0, 0, 0, 0), selfTestFixture(0, 0, 0, 0, 0)}}
	manager := newTestManager(t, JobManagerOptions{
		ResolveDisk:    func(string) (*Disk, error) { return disk, nil },
		Open:           func(string) (ReadHandle, error) { return handle, nil },
		FindExecutable: func(string) string { return "" },
		WakeDisk:       func(Disk) error { return nil }, ScanEvidence: func(Disk) ScanEvidence { return ScanEvidence{} },
	})
	client, _ := workerFixture(t, manager)
	remote := &remoteJobs{client: client}
	job, err := remote.create("scan", disk.Path, map[string]interface{}{"scanMode": "full", "scanSelfTest": true})
	if err != nil {
		t.Fatal(err)
	}
	done := waitForStatus(t, manager, job.ID, "completed", 5*time.Second)
	if handle.starts != 1 || done.Options.ScanSelfTest == nil || !*done.Options.ScanSelfTest || done.Result.(*ScanResult).Stats.BytesRead != disk.Size {
		t.Fatal("NVMe self-test or subsequent block scan lost across pipe")
	}
}
