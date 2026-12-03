package main

import (
	"context"
	"io"
)

type remoteJobs struct{ client *workerClient }

func (s *remoteJobs) list(summary bool) []interface{} {
	var result []interface{}
	if err := s.client.call(workerRequest{Operation: "jobs.list", Summary: summary}, &result); err != nil {
		panic(err)
	}
	return result
}
func (s *remoteJobs) listCurrent(summary bool, include []string) []interface{} {
	var result []interface{}
	if err := s.client.call(workerRequest{Operation: "jobs.current", Summary: summary, IncludeIDs: include}, &result); err != nil {
		panic(err)
	}
	return result
}
func (s *remoteJobs) get(id string) *Job {
	var result *Job
	if err := s.client.call(workerRequest{Operation: "jobs.get", JobID: id}, &result); err != nil {
		panic(err)
	}
	return result
}
func (s *remoteJobs) create(typeName, device string, options map[string]interface{}) (*Job, error) {
	body := make(map[string]interface{}, len(options)+2)
	for key, value := range options {
		body[key] = value
	}
	body["type"], body["device"] = typeName, device
	var result *Job
	err := s.client.call(workerRequest{Operation: "jobs.create", Body: body}, &result)
	return result, err
}
func (s *remoteJobs) cancel(id string) (*Job, error) {
	var result *Job
	err := s.client.call(workerRequest{Operation: "jobs.cancel", JobID: id}, &result)
	return result, err
}
func (s *remoteJobs) remove(id string) error {
	var result bool
	return s.client.call(workerRequest{Operation: "jobs.remove", JobID: id}, &result)
}
func (s *remoteJobs) scanProgress(id string, after int) (*ScanProgressSnapshot, error) {
	var result *ScanProgressSnapshot
	err := s.client.call(workerRequest{Operation: "scan.progress", JobID: id, After: after}, &result)
	return result, err
}
func (s *remoteJobs) scanIssues(id string, offset int64, limit int) (*ScanIssuePage, error) {
	return s.issuePage("scan.issues", id, offset, limit)
}
func (s *remoteJobs) scanIssueRanges(id string, offset int64, limit int) (*ScanIssuePage, error) {
	return s.issuePage("scan.ranges", id, offset, limit)
}
func (s *remoteJobs) issuePage(op, id string, offset int64, limit int) (*ScanIssuePage, error) {
	var result *ScanIssuePage
	err := s.client.call(workerRequest{Operation: op, JobID: id, Offset: offset, Limit: limit}, &result)
	return result, err
}
func (s *remoteJobs) prepareReport(op, id string) (func(io.Writer) error, string, error) {
	stream, err := s.client.stream(context.Background(), workerRequest{Operation: op, JobID: id})
	if err != nil {
		return nil, "", err
	}
	return func(w io.Writer) error { defer stream.Close(); _, err := io.Copy(w, stream); return err }, stream.meta.Filename, nil
}
func (s *remoteJobs) prepareScanReport(id string) (func(io.Writer) error, error) {
	stream, _, err := s.prepareReport("report.json", id)
	return stream, err
}
func (s *remoteJobs) prepareScanHTMLReport(id string) (func(io.Writer) error, string, error) {
	return s.prepareReport("report.html", id)
}
func (s *remoteJobs) shutdown() { s.client.close() }

func remoteAPIOptions(client *workerClient, prefix, publicDir string, localDev bool) apiServerOptions {
	return apiServerOptions{
		Jobs: &remoteJobs{client: client}, Prefix: prefix, PublicDir: publicDir, LocalDev: localDev,
		Inventory: func() (diskInventory, error) {
			var result diskInventory
			err := client.call(workerRequest{Operation: "inventory"}, &result)
			return result, err
		},
		SmartReport: func(device string) (SmartReport, error) {
			var result SmartReport
			err := client.call(workerRequest{Operation: "smart", Device: device}, &result)
			return result, err
		},
		Capabilities: func() (map[string]interface{}, error) {
			var result map[string]interface{}
			err := client.call(workerRequest{Operation: "capabilities"}, &result)
			return result, err
		},
	}
}
