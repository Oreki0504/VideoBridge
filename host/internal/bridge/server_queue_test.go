package bridge

import (
	"context"
	"encoding/binary"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type queueEvent struct {
	ID      string `json:"id"`
	Type    string `json:"type"`
	Payload struct {
		JobID  string `json:"jobId"`
		Status string `json:"status"`
		Code   string `json:"code"`
	} `json:"payload"`
}

type queueHarness struct {
	t         *testing.T
	server    *Server
	requests  *io.PipeWriter
	responses *io.PipeReader
	events    chan queueEvent
	done      chan error
	all       []queueEvent
}

func startQueueHarness(t *testing.T, server *Server) *queueHarness {
	t.Helper()
	input, requests := io.Pipe()
	responses, output := io.Pipe()
	h := &queueHarness{t: t, server: server, requests: requests, responses: responses, events: make(chan queueEvent, 256), done: make(chan error, 1)}
	go func() { h.done <- server.Serve(input, output); output.Close() }()
	go func() {
		defer close(h.events)
		for {
			data, err := ReadFrame(responses)
			if err != nil {
				return
			}
			if strings.Contains(string(data), "synthetic-secret") {
				panic("secret leaked in native protocol")
			}
			var event queueEvent
			if json.Unmarshal(data, &event) == nil {
				h.events <- event
			}
		}
	}()
	t.Cleanup(func() { requests.Close(); responses.Close() })
	return h
}

func (h *queueHarness) send(id, kind string, payload any) {
	h.t.Helper()
	data, err := json.Marshal(map[string]any{"version": 1, "id": id, "type": kind, "payload": payload})
	if err != nil {
		h.t.Fatal(err)
	}
	var header [4]byte
	binary.NativeEndian.PutUint32(header[:], uint32(len(data)))
	if _, err := h.requests.Write(append(header[:], data...)); err != nil {
		h.t.Fatal(err)
	}
}

func (h *queueHarness) count(kind, jobID string) int {
	total := 0
	for _, e := range h.all {
		if e.Type == kind && e.Payload.JobID == jobID {
			total++
		}
	}
	return total
}

func (h *queueHarness) until(check func() bool) {
	h.t.Helper()
	deadline := time.NewTimer(10 * time.Second)
	defer deadline.Stop()
	for !check() {
		select {
		case e, ok := <-h.events:
			if !ok {
				h.t.Fatal("Host closed before expected event", h.all)
			}
			h.all = append(h.all, e)
			if e.Type == "download.started" && h.count("download.accepted", e.Payload.JobID) != 1 {
				h.t.Fatal("started event preceded acceptance", h.all)
			}
		case <-deadline.C:
			h.t.Fatal("timed out waiting for events", h.all)
		}
	}
}

func (h *queueHarness) response(id, kind string) queueEvent {
	h.t.Helper()
	var found queueEvent
	h.until(func() bool {
		for _, e := range h.all {
			if e.ID == id && e.Type == kind {
				found = e
				return true
			}
		}
		return false
	})
	return found
}

func (h *queueHarness) enqueue(id string) string {
	h.t.Helper()
	h.send(id, "download.start", validStart())
	e := h.response(id, "download.accepted")
	if e.Payload.Status != "queued" {
		h.t.Fatal("missing queued acceptance", e)
	}
	return e.Payload.JobID
}

func (h *queueHarness) close() {
	h.t.Helper()
	h.requests.Close()
	select {
	case err := <-h.done:
		if err != nil {
			h.t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		h.t.Fatal("Host failed to stop on EOF")
	}
	for e := range h.events {
		h.all = append(h.all, e)
	}
}

func queueConfig(t *testing.T) (Config, string) {
	t.Helper()
	t.Setenv("VB_FIXTURE_MODE", "cancel")
	cfg := fixtureConfig(t, buildFixture(t))
	root := t.TempDir()
	if err := PrepareCookieRoot(root); err != nil {
		t.Fatal(err)
	}
	return cfg, root
}

func TestServerConcurrentQueueAndCancellation(t *testing.T) {
	cfg, root := queueConfig(t)
	server := &Server{Config: cfg, CookieRoot: root, ConfigPath: filepath.Join(t.TempDir(), "config.json")}
	data, _ := json.Marshal(cfg)
	if err := os.WriteFile(server.ConfigPath, data, 0600); err != nil {
		t.Fatal(err)
	}
	h := startQueueHarness(t, server)
	first, second := h.enqueue("one"), h.enqueue("two")
	h.until(func() bool {
		return h.count("download.progress", first) > 0 && h.count("download.progress", second) > 0
	})
	third, fourth := h.enqueue("three"), h.enqueue("four")
	server.mu.Lock()
	active, queued := len(server.running), len(server.queue)
	removedTask := server.queue[1]
	cookies := removedTask.start.Cookies
	server.mu.Unlock()
	if active != 2 || queued != 2 {
		t.Fatalf("want 2 running and 2 queued; got %d %d", active, queued)
	}
	for _, action := range []string{"host.ytdlp.check", "host.ytdlp.update", "host.ytdlp.rollback", "host.tools.ensure"} {
		payload := any(map[string]string{"channel": "stable"})
		if action == "host.tools.ensure" {
			payload = struct{}{}
		}
		requestID := strings.ReplaceAll(action, ".", "-")
		h.send(requestID, action, payload)
		if e := h.response(requestID, "error"); e.Payload.Code != "BUSY" {
			t.Fatal("tool operation overlapped downloads", e)
		}
	}
	h.send("cancel-four", "download.cancel", map[string]string{"jobId": fourth})
	h.until(func() bool { return h.count("download.cancelled", fourth) == 1 })
	if removedTask.start.Cookies != nil {
		t.Fatal("cancelled queued snapshot retained")
	}
	for _, cookie := range cookies {
		if cookie.Value != "" {
			t.Fatal("queued cookie bytes retained")
		}
	}
	h.send("cancel-one", "download.cancel", map[string]string{"jobId": first})
	h.until(func() bool {
		return h.count("download.cancelled", first) == 1 && h.count("download.progress", third) > 0
	})
	if h.count("download.started", fourth) != 0 {
		t.Fatal("cancelled queued job was started")
	}
	h.send("cancel-four-again", "download.cancel", map[string]string{"jobId": fourth})
	if e := h.response("cancel-four-again", "error"); e.Payload.Code != "JOB_NOT_FOUND" {
		t.Fatal(e)
	}
	h.close()
	if h.count("download.cancelled", fourth) != 1 {
		t.Fatal("queued cancellation duplicated")
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatal("cookie files retained after EOF", entries)
	}
	server.mu.Lock()
	defer server.mu.Unlock()
	if len(server.running) != 0 || len(server.queue) != 0 || server.workers != 0 {
		t.Fatal("scheduler retained tasks after EOF")
	}
}

func TestServerQueueBoundAndEOF(t *testing.T) {
	cfg, root := queueConfig(t)
	server := &Server{Config: cfg, CookieRoot: root}
	h := startQueueHarness(t, server)
	first, second := h.enqueue("one"), h.enqueue("two")
	h.until(func() bool {
		return h.count("download.progress", first) > 0 && h.count("download.progress", second) > 0
	})
	for i := 2; i < maxQueuedDownloads; i++ {
		h.enqueue(strings.Repeat("a", i))
	}
	h.send("overflow", "download.start", validStart())
	if e := h.response("overflow", "error"); e.Payload.Code != "QUEUE_FULL" {
		t.Fatal("unbounded queue", e)
	}
	server.mu.Lock()
	pending := append([]*downloadTask(nil), server.queue...)
	cookieSlices := make([][]Cookie, 0, len(pending))
	for _, task := range pending {
		cookieSlices = append(cookieSlices, task.start.Cookies)
	}
	server.mu.Unlock()
	h.close()
	for _, task := range pending {
		if task.start.Cookies != nil {
			t.Fatal("queued snapshot retained after disconnect")
		}
		if h.count("download.started", task.jobID) != 0 {
			t.Fatal("queued task launched during shutdown")
		}
	}
	for _, cookies := range cookieSlices {
		for _, cookie := range cookies {
			if cookie.Value != "" {
				t.Fatal("snapshot backing slice retained secrets")
			}
		}
	}
	entries, _ := os.ReadDir(root)
	if len(entries) != 0 {
		t.Fatal("cookies retained on disconnect", entries)
	}
}

func TestServerRejectsDownloadsDuringToolOperation(t *testing.T) {
	cfg, root := queueConfig(t)
	server := &Server{Config: cfg, CookieRoot: root, activeID: "setup-test"}
	h := startQueueHarness(t, server)
	h.send("start", "download.start", validStart())
	if e := h.response("start", "error"); e.Payload.Code != "BUSY" {
		t.Fatal("download overlapped tool operation", e)
	}
	h.close()
}

func TestQueueWaitsForAcceptanceBeforeStarting(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	task := &downloadTask{jobID: "test", requestID: "request", start: validStart(), ready: make(chan struct{})}
	server := &Server{queue: []*downloadTask{task}, workers: 1}
	events := make(chan string, 5)
	server.wg.Add(1)
	go server.runDownloadQueue(ctx, func(_ string, kind string, _ any) { events <- kind })
	deadline := time.Now().Add(2 * time.Second)
	for {
		server.mu.Lock()
		pickedUp := len(server.running) == 1
		server.mu.Unlock()
		if pickedUp {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("worker did not pick up task")
		}
		time.Sleep(time.Millisecond)
	}
	select {
	case event := <-events:
		t.Fatal("worker emitted event before acceptance", event)
	case <-time.After(20 * time.Millisecond):
	}
	cancel()
	server.wg.Wait()
	select {
	case event := <-events:
		t.Fatal("worker emitted event after disconnect before acceptance", event)
	default:
	}
	if task.start.Cookies != nil {
		t.Fatal("unstarted snapshot retained")
	}
}
