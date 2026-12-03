package main

import (
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"sync"
	"time"
)

const workerChunkSize = 64 * 1024
const workerRequestLimit = 2 * maxJSONBytes

const (
	workerMetaFrame byte = iota + 1
	workerDataFrame
	workerEndFrame
)

// These descriptors are anonymous pipes inherited by the one application Web
// child. The privileged process never creates an HTTP or Unix-socket listener.
type workerRequest struct {
	ID         uint64                 `json:"id"`
	Operation  string                 `json:"operation"`
	Device     string                 `json:"device,omitempty"`
	JobID      string                 `json:"jobId,omitempty"`
	Summary    bool                   `json:"summary,omitempty"`
	IncludeIDs []string               `json:"includeIds,omitempty"`
	After      int                    `json:"after,omitempty"`
	Offset     int64                  `json:"offset,omitempty"`
	Limit      int                    `json:"limit,omitempty"`
	Body       map[string]interface{} `json:"body,omitempty"`
}

type workerMeta struct {
	Error    string `json:"error,omitempty"`
	Code     string `json:"code,omitempty"`
	Status   int    `json:"status,omitempty"`
	Filename string `json:"filename,omitempty"`
}

type workerFrame struct {
	kind byte
	data []byte
}

type workerFrameWriter struct {
	mu sync.Mutex
	w  io.Writer
}

func (w *workerFrameWriter) frame(id uint64, kind byte, data []byte) error {
	if len(data) > workerChunkSize {
		return errors.New("worker frame exceeds limit")
	}
	var header [13]byte
	binary.BigEndian.PutUint64(header[:8], id)
	header[8] = kind
	binary.BigEndian.PutUint32(header[9:], uint32(len(data)))
	w.mu.Lock()
	defer w.mu.Unlock()
	if _, err := w.w.Write(header[:]); err != nil {
		return err
	}
	_, err := w.w.Write(data)
	return err
}

type workerDataWriter struct {
	frames *workerFrameWriter
	id     uint64
	ctx    context.Context
	credit <-chan struct{}
}

func (w workerDataWriter) Write(data []byte) (int, error) {
	written := 0
	for len(data) > 0 {
		n := min(len(data), workerChunkSize)
		if w.credit != nil {
			select {
			case <-w.credit:
			case <-w.ctx.Done():
				return written, w.ctx.Err()
			}
		}
		if err := w.frames.frame(w.id, workerDataFrame, data[:n]); err != nil {
			return written, err
		}
		written += n
		data = data[n:]
	}
	return written, nil
}

type workerPending struct {
	frames chan workerFrame
	done   chan struct{}
	once   sync.Once
	err    error
}

func (p *workerPending) fail(err error) {
	p.once.Do(func() { p.err = err; close(p.done) })
}

type workerClient struct {
	read     io.ReadCloser
	write    io.WriteCloser
	writeMu  sync.Mutex
	mu       sync.Mutex
	next     uint64
	pending  map[uint64]*workerPending
	closed   bool
	closeOne sync.Once
}

func newWorkerClient(read io.ReadCloser, write io.WriteCloser) *workerClient {
	c := &workerClient{read: read, write: write, pending: make(map[uint64]*workerPending)}
	go c.readFrames()
	return c
}

func workerUnavailable() error {
	return newJobError("磁盘任务服务连接已断开，请重新打开应用", "WORKER_UNAVAILABLE", 503)
}

func (c *workerClient) close() {
	c.closeOne.Do(func() {
		c.mu.Lock()
		c.closed = true
		for _, p := range c.pending {
			p.fail(workerUnavailable())
		}
		c.mu.Unlock()
		_ = c.write.Close()
		_ = c.read.Close()
	})
}

func (c *workerClient) readFrames() {
	defer c.close()
	for {
		var header [13]byte
		if _, err := io.ReadFull(c.read, header[:]); err != nil {
			return
		}
		id, kind, size := binary.BigEndian.Uint64(header[:8]), header[8], binary.BigEndian.Uint32(header[9:])
		if size > workerChunkSize || kind < workerMetaFrame || kind > workerEndFrame {
			return
		}
		data := make([]byte, size)
		if _, err := io.ReadFull(c.read, data); err != nil {
			return
		}
		c.mu.Lock()
		p := c.pending[id]
		c.mu.Unlock()
		if p == nil {
			continue // A disconnected report consumer must not block other tasks.
		}
		select {
		case p.frames <- workerFrame{kind: kind, data: data}:
		case <-p.done:
		default:
			// Each request has eight data credits; a conforming worker
			// cannot overrun this bounded queue even for a slow download.
			p.fail(workerUnavailable())
		}
	}
}

type workerStream struct {
	client  *workerClient
	id      uint64
	pending *workerPending
	ctx     context.Context
	meta    workerMeta
	buffer  []byte
	ended   bool
}

func (s *workerStream) nextFrame() (workerFrame, error) {
	select {
	case frame := <-s.pending.frames:
		if frame.kind == workerDataFrame {
			if err := s.client.writeRequest(workerRequest{ID: s.id, Operation: "ack"}); err != nil {
				return workerFrame{}, workerUnavailable()
			}
		}
		return frame, nil
	case <-s.pending.done:
		return workerFrame{}, s.pending.err
	case <-s.ctx.Done():
		return workerFrame{}, newJobError("磁盘任务服务响应超时，请刷新任务状态", "WORKER_TIMEOUT", 504)
	}
}

func (s *workerStream) Read(target []byte) (int, error) {
	for len(s.buffer) == 0 && !s.ended {
		frame, err := s.nextFrame()
		if err != nil {
			return 0, err
		}
		switch frame.kind {
		case workerDataFrame:
			s.buffer = frame.data
		case workerEndFrame:
			s.ended = true
			if len(frame.data) > 0 {
				var meta workerMeta
				if json.Unmarshal(frame.data, &meta) != nil {
					return 0, workerUnavailable()
				}
				return 0, newJobError(meta.Error, meta.Code, meta.Status)
			}
		default:
			return 0, workerUnavailable()
		}
	}
	if len(s.buffer) == 0 {
		return 0, io.EOF
	}
	n := copy(target, s.buffer)
	s.buffer = s.buffer[n:]
	return n, nil
}

func (s *workerStream) Close() error {
	s.client.mu.Lock()
	delete(s.client.pending, s.id)
	s.client.mu.Unlock()
	s.pending.fail(io.ErrClosedPipe)
	if !s.ended {
		_ = s.client.writeRequest(workerRequest{ID: s.id, Operation: "abort"})
	}
	return nil
}

func (c *workerClient) writeRequest(request workerRequest) error {
	data, err := json.Marshal(request)
	if err != nil || len(data) > workerRequestLimit {
		return newJobError("任务请求过大或参数无效", "INVALID_ARGUMENT", 400)
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], uint32(len(data)))
	c.writeMu.Lock()
	defer c.writeMu.Unlock()
	_, err = c.write.Write(append(header[:], data...))
	return err
}

func (c *workerClient) stream(ctx context.Context, request workerRequest) (*workerStream, error) {
	c.mu.Lock()
	if c.closed || len(c.pending) >= 64 {
		c.mu.Unlock()
		return nil, workerUnavailable()
	}
	c.next++
	request.ID = c.next
	p := &workerPending{frames: make(chan workerFrame, 16), done: make(chan struct{})}
	c.pending[request.ID] = p
	c.mu.Unlock()
	s := &workerStream{client: c, id: request.ID, pending: p, ctx: ctx}
	if err := c.writeRequest(request); err != nil {
		s.Close()
		return nil, err
	}
	frame, err := s.nextFrame()
	if err != nil {
		s.Close()
		return nil, err
	}
	if frame.kind != workerMetaFrame || json.Unmarshal(frame.data, &s.meta) != nil {
		s.Close()
		return nil, workerUnavailable()
	}
	if s.meta.Error != "" {
		s.Close()
		return nil, newJobError(s.meta.Error, s.meta.Code, s.meta.Status)
	}
	return s, nil
}

func (c *workerClient) call(request workerRequest, result interface{}) error {
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	s, err := c.stream(ctx, request)
	if err != nil {
		return err
	}
	defer s.Close()
	decoder := json.NewDecoder(s)
	decoder.UseNumber()
	if err := decoder.Decode(result); err != nil {
		return err
	}
	// Observe a terminal frame/error even when JSON already contains a full value.
	_, err = io.Copy(io.Discard, s)
	return err
}

func readWorkerRequest(r io.Reader) (workerRequest, error) {
	var header [4]byte
	if _, err := io.ReadFull(r, header[:]); err != nil {
		return workerRequest{}, err
	}
	size := binary.BigEndian.Uint32(header[:])
	if size == 0 || size > workerRequestLimit {
		return workerRequest{}, errors.New("invalid worker request length")
	}
	data := make([]byte, size)
	if _, err := io.ReadFull(r, data); err != nil {
		return workerRequest{}, err
	}
	var request workerRequest
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.UseNumber()
	decoder.DisallowUnknownFields()
	if err := decoder.Decode(&request); err != nil {
		return workerRequest{}, err
	}
	if decoder.Decode(&struct{}{}) != io.EOF || request.ID == 0 {
		return workerRequest{}, fmt.Errorf("invalid worker request")
	}
	return request, nil
}
