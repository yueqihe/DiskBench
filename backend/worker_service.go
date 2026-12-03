package main

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"sync"
)

type diskInventory struct {
	Disks          []Disk         `json:"disks"`
	StorageSpaces  []StorageSpace `json:"storageSpaces"`
	StorageWarning string         `json:"storageWarning,omitempty"`
}

type workerService struct {
	jobs      *JobManager
	mock      bool
	disks     []Disk
	find      func(string) string
	listDisks func(func(string) string) ([]Disk, error)
	listSpace func([]Disk, func(string) string) ([]StorageSpace, error)
	smart     func(Disk, func(string) string, smartExecutor) (SmartReport, error)
}

func newWorkerService(jobs *JobManager, mock bool, disks []Disk) *workerService {
	return &workerService{jobs: jobs, mock: mock, disks: disks, find: findExecutable,
		listDisks: listDisks, listSpace: listStorageSpaces, smart: readSmartReport}
}

func (s *workerService) inventory() (diskInventory, error) {
	if s.mock {
		return diskInventory{Disks: s.disks, StorageSpaces: defaultMockSpaces(s.disks)}, nil
	}
	disks, err := s.listDisks(s.find)
	if err != nil {
		return diskInventory{}, newJobError("无法读取当前磁盘列表", "DISK_LIST_FAILED", 500)
	}
	spaces, err := s.listSpace(disks, s.find)
	result := diskInventory{Disks: disks, StorageSpaces: spaces}
	if err != nil {
		result.StorageSpaces = []StorageSpace{}
		result.StorageWarning = "暂时无法读取存储空间，可继续扫描物理磁盘；文件测速请稍后刷新重试。"
	}
	return result, nil
}

func (s *workerService) smartReport(device string) (SmartReport, error) {
	if !safeDevicePattern.MatchString(device) {
		return SmartReport{}, newJobError("设备路径无效", "INVALID_ARGUMENT", 400)
	}
	disks := s.disks
	if !s.mock {
		var err error
		disks, err = s.listDisks(s.find)
		if err != nil {
			return SmartReport{}, newJobError("无法读取当前磁盘列表", "DISK_LIST_FAILED", 500)
		}
	}
	for _, disk := range disks {
		if disk.Path == device {
			if s.mock {
				return mockSmartReport(disk), nil
			}
			return s.smart(disk, s.find, nil)
		}
	}
	return SmartReport{}, newJobError("所选物理磁盘已断开或不存在", "DISK_NOT_FOUND", 404)
}

func (s *workerService) capabilities() map[string]interface{} {
	return map[string]interface{}{
		"scan": s.mock || s.find("lsblk") != "", "dd": true,
		"fio": s.mock || s.find("fio") != "", "fstrim": s.mock || s.find("fstrim") != "",
		"smart": s.mock || s.find("smartctl") != "", "mock": s.mock, "recordedRepair": true,
	}
}

func validateWorkerRequest(r workerRequest) error {
	invalid := func() error { return newJobError("特权任务参数无效", "INVALID_ARGUMENT", 400) }
	switch r.Operation {
	case "inventory", "capabilities", "jobs.list":
	case "smart":
		if !safeDevicePattern.MatchString(r.Device) {
			return invalid()
		}
	case "jobs.current":
		if len(r.IncludeIDs) > 256 {
			return invalid()
		}
		for _, id := range r.IncludeIDs {
			if !jobIDPattern.MatchString(id) {
				return invalid()
			}
		}
	case "jobs.create":
		allowed := map[string]bool{}
		for _, key := range []string{"type", "device", "resumeFrom", "scanRepairFrom", "scanMode", "scanExactSectors", "scanDeepLocate", "scanSelfTest", "scanRepair", "scanRepairAfterMs", "scanRepairAcknowledged", "sampleMiB", "speedRuns", "speedPreset", "speedPosition", "speedOperation", "speedPattern", "speedBlockSize", "speedQueueDepth", "speedThreads", "speedIOEngine", "speedProfileRow", "speedTarget", "speedDirectIO", "speedTrim", "speedProfile", "rawWriteAcknowledged", "expectedDisk", "expectedStorageSpace"} {
			allowed[key] = true
		}
		for key := range r.Body {
			if !allowed[key] {
				return invalid()
			}
		}
		if err := validateCreateJobBody(r.Body); err != nil {
			return err
		}
	case "jobs.get", "jobs.cancel", "jobs.remove", "scan.progress", "scan.issues", "scan.ranges", "report.json", "report.html":
		if !jobIDPattern.MatchString(r.JobID) {
			return invalid()
		}
		if r.Operation == "scan.progress" && (r.After < 0 || r.After > quickScanCellCount) {
			return invalid()
		}
		if (r.Operation == "scan.issues" || r.Operation == "scan.ranges") && (r.Offset < 0 || r.Limit < 1 || r.Limit > 200) {
			return invalid()
		}
	default:
		return newJobError("不支持的特权任务操作", "OPERATION_NOT_ALLOWED", 400)
	}
	return nil
}

// Only typed device/job operations cross the privilege boundary. No URLs,
// request headers, executable names, shell commands or filesystem paths are
// accepted as instructions. JobManager independently resolves device identity,
// storage membership, acknowledgments and all existing write safety gates.
func (s *workerService) prepare(r workerRequest) (interface{}, func(io.Writer) error, string, error) {
	if err := validateWorkerRequest(r); err != nil {
		return nil, nil, "", err
	}
	switch r.Operation {
	case "inventory":
		v, err := s.inventory()
		return v, nil, "", err
	case "capabilities":
		return s.capabilities(), nil, "", nil
	case "smart":
		v, err := s.smartReport(r.Device)
		return v, nil, "", err
	case "jobs.list":
		return s.jobs.list(r.Summary), nil, "", nil
	case "jobs.current":
		return s.jobs.listCurrent(r.Summary, r.IncludeIDs), nil, "", nil
	case "jobs.get":
		return s.jobs.get(r.JobID), nil, "", nil
	case "jobs.create":
		v, err := s.jobs.create(r.Body["type"].(string), r.Body["device"].(string), r.Body)
		return v, nil, "", err
	case "jobs.cancel":
		v, err := s.jobs.cancel(r.JobID)
		return v, nil, "", err
	case "jobs.remove":
		return true, nil, "", s.jobs.remove(r.JobID)
	case "scan.progress":
		v, err := s.jobs.scanProgress(r.JobID, r.After)
		return v, nil, "", err
	case "scan.issues":
		v, err := s.jobs.scanIssues(r.JobID, r.Offset, r.Limit)
		return v, nil, "", err
	case "scan.ranges":
		v, err := s.jobs.scanIssueRanges(r.JobID, r.Offset, r.Limit)
		return v, nil, "", err
	case "report.json":
		stream, err := s.jobs.prepareScanReport(r.JobID)
		return nil, stream, "", err
	case "report.html":
		stream, name, err := s.jobs.prepareScanHTMLReport(r.JobID)
		return nil, stream, name, err
	}
	return nil, nil, "", errors.New("unreachable worker operation")
}

type workerActive struct {
	ctx    context.Context
	cancel context.CancelFunc
	credit chan struct{}
}

func serveWorker(input io.Reader, output io.Writer, service *workerService) error {
	frames := &workerFrameWriter{w: output}
	var mu sync.Mutex
	active := map[uint64]*workerActive{}
	defer func() {
		mu.Lock()
		defer mu.Unlock()
		for _, a := range active {
			a.cancel()
		}
	}()
	for {
		r, err := readWorkerRequest(input)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		mu.Lock()
		if r.Operation == "ack" || r.Operation == "abort" {
			if a := active[r.ID]; a != nil {
				if r.Operation == "abort" {
					a.cancel()
				} else {
					select {
					case a.credit <- struct{}{}:
					default:
					}
				}
			}
			mu.Unlock()
			continue
		}
		if active[r.ID] != nil {
			mu.Unlock()
			return errors.New("duplicate worker request ID")
		}
		if len(active) >= 32 {
			mu.Unlock()
			meta, _ := json.Marshal(workerMeta{Error: "磁盘任务服务繁忙，请稍后重试", Code: "WORKER_BUSY", Status: 503})
			if err := frames.frame(r.ID, workerMetaFrame, meta); err != nil {
				return err
			}
			continue
		}
		ctx, cancel := context.WithCancel(context.Background())
		a := &workerActive{ctx: ctx, cancel: cancel, credit: make(chan struct{}, 8)}
		for i := 0; i < 8; i++ {
			a.credit <- struct{}{}
		}
		active[r.ID] = a
		mu.Unlock()
		go func(r workerRequest, a *workerActive) {
			defer func() { a.cancel(); mu.Lock(); delete(active, r.ID); mu.Unlock() }()
			started := false
			finishError := func(err error) {
				mapped := mapJobError(err)
				data, _ := json.Marshal(workerMeta{Error: mapped.message, Code: mapped.apiCode, Status: mapped.statusCode})
				kind := workerMetaFrame
				if started {
					kind = workerEndFrame
				}
				_ = frames.frame(r.ID, kind, data)
			}
			defer func() {
				if recover() != nil {
					finishError(errors.New("worker operation panic"))
				}
			}()
			value, stream, filename, err := service.prepare(r)
			if err != nil {
				finishError(err)
				return
			}
			meta, _ := json.Marshal(workerMeta{Filename: filename})
			if err = frames.frame(r.ID, workerMetaFrame, meta); err != nil {
				if stream != nil {
					_ = stream(failingWriter{})
				}
				return
			}
			started = true
			writer := workerDataWriter{frames: frames, id: r.ID, ctx: a.ctx, credit: a.credit}
			if stream != nil {
				err = stream(writer)
			} else {
				err = json.NewEncoder(writer).Encode(value)
			}
			if err != nil {
				finishError(err)
				return
			}
			_ = frames.frame(r.ID, workerEndFrame, nil)
		}(r, a)
	}
}

// Calling a prepared stream releases its snapshot file even if its caller has
// already disconnected before response headers can be delivered.
type failingWriter struct{}

func (failingWriter) Write([]byte) (int, error) { return 0, io.ErrClosedPipe }
