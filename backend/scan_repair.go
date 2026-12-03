package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"strings"
	"time"
)

const repairBackupLimitBytes = int64(8 * 1024 * 1024 * 1024)
const repairBackupReserveBytes = int64(1024 * 1024 * 1024)

// Repair writes only successfully read original bytes, never a test pattern.
type RepairHandle interface {
	WriteHandle
	Sync() error
}

type ScanRepairRecord struct {
	SpeedOutcome    string    `json:"speedOutcome,omitempty"`
	CurrentBeforeMs *float64  `json:"currentBeforeMs,omitempty"`
	BeforeRepeatMs  *float64  `json:"beforeRepeatMs,omitempty"`
	SpeedChecks     []float64 `json:"speedChecks,omitempty"`
	SpeedLoad       *ScanLoad `json:"speedLoad,omitempty"`
	BeforeLoad      *ScanLoad `json:"beforeLoad,omitempty"`
	Outcome         string    `json:"outcome"`
	BeforeMs        float64   `json:"beforeMs"`
	AfterMs         *float64  `json:"afterMs,omitempty"`
	WrittenBytes    int64     `json:"writtenBytes"`
	BackupFile      string    `json:"backupFile,omitempty"`
	Detail          string    `json:"detail,omitempty"`
}

type ScanRepairStats struct {
	Improved     int64 `json:"improved,omitempty"`
	Candidates   int64 `json:"candidates"`
	Pending      int64 `json:"pending"`
	Verified     int64 `json:"verified"`
	StillSlow    int64 `json:"stillSlow"`
	Skipped      int64 `json:"skipped"`
	Failed       int64 `json:"failed"`
	WrittenBytes int64 `json:"writtenBytes"`
}

func parseScanRepairThreshold(value interface{}) (int64, bool) {
	var number float64
	switch value := value.(type) {
	case int:
		number = float64(value)
	case int64:
		number = float64(value)
	case float64:
		number = value
	case json.Number:
		var err error
		number, err = value.Float64()
		if err != nil {
			return 0, false
		}
	default:
		return 0, false
	}
	if math.IsNaN(number) || math.IsInf(number, 0) || number != math.Trunc(number) || number < 1 || number > 60000 {
		return 0, false
	}
	return int64(number), true
}

func scanRepairThreshold(job *Job) float64 {
	if job.Options.ScanRepair == nil || !*job.Options.ScanRepair {
		return 0
	}
	if job.Options.ScanRepairAfterMs == nil {
		return 500
	}
	return float64(*job.Options.ScanRepairAfterMs)
}

func scanRepairBlockedReason(disk *Disk) string {
	if disk == nil || strings.TrimSpace(disk.Serial) == "" {
		return "无法可靠核对磁盘身份，不能执行慢扇区修复"
	}
	if disk.IsSystem {
		return "系统盘不能执行慢扇区修复"
	}
	if disk.ReadOnly {
		return "只读磁盘不能执行慢扇区修复"
	}
	if len(disk.Mountpoints) > 0 {
		return "请先卸载磁盘及其分区，再执行慢扇区修复"
	}
	if disk.LogicalSectorSize != 512 && disk.LogicalSectorSize != 4096 {
		return "慢扇区修复需要明确的 512 B 或 4 KiB 逻辑扇区信息"
	}
	var blockedFileSystems []string
	for _, fs := range disk.FileSystems {
		kind := strings.ToLower(fs)
		// A ZFS label may belong to an exported or abandoned pool. It does not
		// establish current use. The Linux O_EXCL repair handle must succeed
		// before scanning or writing, and rejects devices held by active ZFS.
		if strings.Contains(kind, "raid") || strings.Contains(kind, "lvm") || strings.Contains(kind, "luks") || strings.Contains(kind, "bcache") || kind == "swap" {
			blockedFileSystems = append(blockedFileSystems, strings.TrimSpace(fs))
		}
	}
	if len(blockedFileSystems) > 0 {
		return fmt.Sprintf("检测到 %s 标记，不能直接执行慢扇区修复", strings.Join(blockedFileSystems, "、"))
	}
	return ""
}

// The open itself can block. Cancellation keeps its late close accounted for.
func (m *JobManager) awaitOpenRepair(job *Job) (RepairHandle, error) {
	m.mu.Lock()
	cancel := m.cancels[job.ID]
	m.mu.Unlock()
	if cancel == nil {
		return m.openRepairFn(job.Device)
	}
	select {
	case <-cancel.ctx.Done():
		return nil, errCancelled
	default:
	}
	type result struct {
		handle RepairHandle
		err    error
	}
	ch := make(chan result, 1)
	cancel.pending.Add(1)
	go func() {
		defer cancel.pending.Done()
		h, err := m.openRepairFn(job.Device)
		ch <- result{h, err}
	}()
	select {
	case r := <-ch:
		return r.handle, r.err
	case <-cancel.ctx.Done():
		cancel.pending.Add(1)
		go func() {
			defer cancel.pending.Done()
			r := <-ch
			if r.handle != nil {
				m.closeHandle(r.handle)
			}
		}()
		return nil, errCancelled
	}
}

func applyScanRepairStats(stats *ScanRepairStats, record *ScanRepairRecord) {
	switch record.Outcome {
	case "pending":
		stats.Candidates++
		stats.Pending++
	case "skipped":
		stats.Candidates++
		stats.Skipped++
	case "verified", "still_slow", "failed":
		stats.Pending = max(0, stats.Pending-1)
		if record.Outcome == "verified" {
			stats.Verified++
			if record.SpeedOutcome == "improved" {
				stats.Improved++
			}
		} else if record.Outcome == "still_slow" {
			stats.StillSlow++
		} else {
			stats.Failed++
		}
		stats.WrittenBytes += record.WrittenBytes
	}
}

func (m *JobManager) recordRepairEvent(job *Job, cell *ScanCell, read ScanReadLatency, record ScanRepairRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	r := BadRange{Offset: read.Offset, Length: int64(read.Bytes), Outcome: "rewrite", Code: "SLOW_REWRITE_" + strings.ToUpper(record.Outcome), Repair: &record}
	return m.recordScanIssuesLocked(job, cell, []BadRange{r})
}

// Keep original bytes after history deletion/pruning. Metadata identifies the
// disk and exact byte ranges; the UI/report never embeds disk content.
func (m *JobManager) saveRepairBackup(job *Job, read ScanReadLatency, original []byte) (string, error) {
	m.repairBackupMu.Lock()
	defer m.repairBackupMu.Unlock()
	if !jobIDPattern.MatchString(job.ID) {
		return "", errors.New("修复任务 ID 无效")
	}
	root := filepath.Join(m.dataDir, "repair-backups")
	dir := filepath.Join(root, job.ID)
	for _, path := range []string{root, dir} {
		if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
			return "", err
		}
		info, err := os.Lstat(path)
		if err != nil || !info.IsDir() || info.Mode()&os.ModeSymlink != 0 {
			return "", errors.New("修复备份目录无效，已停止写回")
		}
	}
	if !m.repairBackupUsageLoaded {
		var total int64
		if err := filepath.WalkDir(root, func(path string, entry fs.DirEntry, err error) error {
			if err != nil {
				return err
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return errors.New("修复备份中存在符号链接，已停止写回")
			}
			if !entry.IsDir() {
				info, err := entry.Info()
				if err != nil {
					return err
				}
				if !info.Mode().IsRegular() {
					return errors.New("修复备份中存在异常文件")
				}
				total += info.Size()
			}
			return nil
		}); err != nil {
			return "", err
		}
		m.repairBackupBytes, m.repairBackupUsageLoaded = total, true
	}
	metadata, err := json.Marshal(struct {
		Version int          `json:"version"`
		JobID   string       `json:"jobId"`
		Device  string       `json:"device"`
		Disk    DiskSnapshot `json:"disk"`
		Options JobOptions   `json:"options"`
	}{1, job.ID, job.Device, job.Disk, job.Options})
	if err != nil {
		return "", err
	}
	metaPath := filepath.Join(dir, "metadata.json")
	_, metaErr := os.Lstat(metaPath)
	if metaErr != nil && !os.IsNotExist(metaErr) {
		return "", metaErr
	}
	needed := int64(len(original))
	if os.IsNotExist(metaErr) {
		needed += int64(len(metadata))
	}
	if needed > repairBackupLimitBytes-m.repairBackupBytes {
		return "", errors.New("修复备份已达到 8 GiB 上限，请清理不再需要的备份后重启应用；本次未写回")
	}
	freeFn := m.repairFreeBytes
	if freeFn == nil {
		freeFn = filesystemFreeBytes
	}
	free, err := freeFn(m.dataDir)
	if err != nil {
		return "", fmt.Errorf("无法核对修复备份可用空间：%w", err)
	}
	if free < needed+repairBackupReserveBytes {
		return "", errors.New("修复备份空间不足，需保留至少 1 GiB；本次未写回")
	}
	writeOnce := func(path string, data []byte) error {
		f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
		if err != nil {
			return err
		}
		n, writeErr := f.Write(data)
		m.repairBackupBytes += int64(n)
		err = writeErr
		if err == nil {
			err = f.Sync()
		}
		closeErr := f.Close()
		if err == nil {
			err = closeErr
		}
		return err
	}
	if os.IsNotExist(metaErr) {
		if err := writeOnce(metaPath, metadata); err != nil {
			return "", err
		}
	}
	name := fmt.Sprintf("%d-%d.bin", read.Offset, read.Bytes)
	if err := writeOnce(filepath.Join(dir, name), original); err != nil {
		return "", err
	}
	if err := syncRepairBackupDirectory(dir); err != nil {
		return "", err
	}
	if err := syncRepairBackupDirectory(root); err != nil {
		return "", err
	}
	if err := syncRepairBackupDirectory(m.dataDir); err != nil {
		return "", err
	}
	return name, nil
}

func (m *JobManager) repairSlowRequests(job *Job, cell *ScanCell, handle RepairHandle, source []byte, start int64, region *readRegionResult) error {
	threshold := scanRepairThreshold(job)
	if threshold == 0 || handle == nil || region.errorCount != 0 || region.bytesRead != len(source) {
		return nil
	}
	for _, sample := range region.slowReads {
		if sample.Ms < threshold || (sample.Ms == threshold && job.Options.ScanRepairFrom == "") {
			continue
		}
		sector := job.Disk.LogicalSectorSize
		index := sample.Offset - start
		if sector <= 0 || sample.Offset%sector != 0 || int64(sample.Bytes)%sector != 0 || sample.Bytes <= 0 || sample.Bytes > scanLatencyRequestBytes || index < 0 || index > int64(len(source)-sample.Bytes) {
			return errors.New("慢扇区修复范围未正确对齐，已停止")
		}
		current, err := m.assertDiskIdentity(job)
		if err != nil {
			return err
		}
		if reason := scanRepairBlockedReason(current); reason != "" {
			return newJobError(reason, "SCAN_REPAIR_NOT_ALLOWED", 409)
		}
		physicalSectorSize := current.PhysicalSectorSize
		if physicalSectorSize <= 0 {
			physicalSectorSize = current.LogicalSectorSize
		}
		if current.LogicalSectorSize != job.Disk.LogicalSectorSize || physicalSectorSize != job.Disk.PhysicalSectorSize {
			return errors.New("磁盘扇区格式已变化，停止慢扇区修复")
		}
		m.mu.Lock()
		job.Phase = fmt.Sprintf("备份并写回慢区 LBA %d（%.1f ms）", sample.Offset/sector, sample.Ms)
		m.mu.Unlock()
		original := scanBuffer(sample.Bytes)
		copy(original, source[int(index):int(index)+sample.Bytes])
		check := scanBuffer(sample.Bytes)
		beforeLoad := m.newScanLoadMonitor(job.Device)
		beforeStarted := time.Now()
		n, err := m.readScanRequest(job, handle, check, sample.Offset)
		beforeMs := float64(time.Since(beforeStarted).Nanoseconds()) / 1e6
		beforeActivity := beforeLoad.observe(int64(max(0, n)), true)
		if err != nil || n != len(check) || !bytes.Equal(original, check) {
			detail := "复读不完整或数据与首次读取不同，跳过写入"
			if logErr := m.recordRepairEvent(job, cell, sample, ScanRepairRecord{Outcome: "skipped", BeforeMs: sample.Ms, Detail: detail}); logErr != nil {
				return logErr
			}
			if err != nil {
				return err
			}
			continue
		}
		backup, err := m.saveRepairBackup(job, sample, original)
		if err != nil {
			return fmt.Errorf("修复备份保存失败，未提交写入：%w", err)
		}
		pending := ScanRepairRecord{Outcome: "pending", BeforeMs: sample.Ms, BackupFile: backup}
		currentBefore := sample.Ms
		if job.Options.ScanRepairFrom != "" && cell.MaxReadLatency != nil {
			currentBefore = cell.MaxReadLatency.Ms
		}
		pending.CurrentBeforeMs, pending.BeforeRepeatMs = &currentBefore, &beforeMs
		pending.BeforeLoad = beforeActivity
		if err := m.recordRepairEvent(job, cell, sample, pending); err != nil {
			return err
		}
		if err := syncRepairBackupDirectory(m.jobsDir); err != nil {
			return fmt.Errorf("修复记录无法持久保存，未提交写入：%w", err)
		}
		current, err = m.assertDiskIdentity(job)
		if err != nil {
			return err
		}
		if reason := scanRepairBlockedReason(current); reason != "" {
			return newJobError(reason, "SCAN_REPAIR_NOT_ALLOWED", 409)
		}
		physicalSectorSize = current.PhysicalSectorSize
		if physicalSectorSize <= 0 {
			physicalSectorSize = current.LogicalSectorSize
		}
		if current.LogicalSectorSize != job.Disk.LogicalSectorSize || physicalSectorSize != job.Disk.PhysicalSectorSize {
			return errors.New("磁盘扇区格式已变化，停止慢扇区修复")
		}
		// A durable intent and original-data backup must precede the write.
		written, writeErr := waitScanOperation(m, job, "写回", sample.Offset, sample.Bytes, func() (int, error) {
			n, err := handle.WriteAt(original, sample.Offset)
			if n < 0 || n > len(original) {
				return 0, errors.New("写回返回无效字节数")
			}
			if err == nil && n != len(original) {
				err = io.ErrShortWrite
			}
			if err != nil {
				return n, err
			}
			return n, handle.Sync()
		})
		final := pending
		final.Outcome, final.WrittenBytes = "failed", int64(written)
		if writeErr == nil {
			afterLoad := m.newScanLoadMonitor(job.Device)
			verify := scanBuffer(sample.Bytes)
			began := time.Now()
			n, readErr := m.readScanRequest(job, handle, verify, sample.Offset)
			elapsed := float64(time.Since(began).Nanoseconds()) / 1e6
			final.AfterMs = &elapsed
			final.SpeedChecks = []float64{elapsed}
			if readErr != nil {
				writeErr = readErr
			} else if n != len(verify) || !bytes.Equal(original, verify) {
				writeErr = errors.New("写回后读回校验失败，原始数据备份已保留")
			} else {
				final.Outcome = "verified"
				// A second exact read separates content verification from a
				// repeatable speed result. Never issue another write to this range.
				began = time.Now()
				n, readErr = m.readScanRequest(job, handle, verify, sample.Offset)
				final.SpeedChecks = append(final.SpeedChecks, float64(time.Since(began).Nanoseconds())/1e6)
				final.AfterMs = floatPtr(max(final.SpeedChecks[0], final.SpeedChecks[1]))
				final.SpeedLoad = afterLoad.observe(int64(len(verify)+max(0, n)), true)
				if readErr != nil {
					writeErr = readErr
				} else if n != len(verify) || !bytes.Equal(original, verify) {
					writeErr = errors.New("修复后复测数据校验失败，原始数据备份已保留")
				}
				if writeErr == nil {
					_, _, severe := scanReadThresholds(job.Disk.Rotational)
					final.SpeedOutcome = repairSpeedOutcome(currentBefore, beforeMs, final.SpeedChecks, math.Min(threshold, severe), beforeActivity, final.SpeedLoad)
					if final.SpeedOutcome == "still_slow" {
						final.Outcome = "still_slow"
					}
					final.Detail = "写回校验通过；" + repairSpeedNote(&final, math.Min(threshold, severe))
					proof := &ScanSlowBlock{Offset: sample.Offset, Bytes: sample.Bytes, FirstMs: final.SpeedChecks[0], RepeatMs: final.SpeedChecks[1], Source: "repair", Load: final.SpeedLoad}
					m.mu.Lock()
					temporary := *cell
					temporary.SlowBadBlock = proof
					if scanPersistentSlowBlock(temporary, job.Disk.Rotational) != nil {
						cell.SlowBadBlock = proof
						cell.Status = "severe"
					}
					m.mu.Unlock()
				}
			}
		}
		if writeErr != nil {
			final.Outcome = "failed"
			final.SpeedOutcome = "unconfirmed"
			final.Detail = writeErr.Error()
			if errors.Is(writeErr, errCancelled) || errors.Is(writeErr, errScanWaitTimeout) {
				// Leave the durable intent pending: interruption cannot establish
				// whether the device finished a write or persisted its contents.
				final.Outcome = "uncertain"
				final.Detail += "；写回可能仍在执行，最终写回结果无法确定，原始备份已保留"
			}
		}
		if err := m.recordRepairEvent(job, cell, sample, final); err != nil {
			return err
		}
		if writeErr == nil && len(final.SpeedChecks) == 2 && final.SpeedLoad != nil && !final.SpeedLoad.BackgroundActivity {
			region.postRepairReads = append(region.postRepairReads, ScanReadLatency{Offset: sample.Offset, Bytes: sample.Bytes, Ms: *final.AfterMs})
			m.mu.Lock()
			if proof := cell.SlowBadBlock; proof != nil && proof.Offset == sample.Offset && proof.Bytes == sample.Bytes {
				_, _, severe := scanReadThresholds(job.Disk.Rotational)
				if final.SpeedChecks[0] < severe && final.SpeedChecks[1] < severe {
					cell.SlowBadBlock = nil
				}
			}
			m.mu.Unlock()
		}
		if writeErr != nil {
			m.mu.Lock()
			cell.Status = "error"
			m.mu.Unlock()
			return writeErr
		}
	}
	return nil
}
