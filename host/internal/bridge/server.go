package bridge

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"io"
	"strings"
	"sync"
	"time"
)

type Server struct {
	Config     Config
	ConfigPath string
	CookieRoot string
	mu         sync.Mutex
	activeID   string
	cancel     context.CancelFunc
	queue      []*downloadTask
	workers    int
	running    map[string]context.CancelFunc
	wg         sync.WaitGroup
}

type downloadTask struct {
	requestID string
	jobID     string
	start     Start
	cfg       Config
	ready     chan struct{}
}

const maxConcurrentDownloads = 2
const maxQueuedDownloads = 30

func clearTaskCookies(task *downloadTask) {
	for i := range task.start.Cookies {
		task.start.Cookies[i] = Cookie{}
	}
	task.start.Cookies = nil
}

func (s *Server) hasDownloadsLocked() bool {
	return s.activeID != "" || len(s.queue) > 0 || s.workers > 0
}

func (s *Server) runDownloadQueue(ctx context.Context, send func(string, string, any)) {
	defer s.wg.Done()
	for {
		s.mu.Lock()
		if ctx.Err() != nil || len(s.queue) == 0 {
			s.workers--
			s.mu.Unlock()
			return
		}
		task := s.queue[0]
		s.queue[0] = nil
		s.queue = s.queue[1:]
		jobCtx, cancel := context.WithCancel(ctx)
		if s.running == nil {
			s.running = make(map[string]context.CancelFunc)
		}
		s.running[task.jobID] = cancel
		s.mu.Unlock()
		// An existing worker can pick up the new task before the acceptance
		// response is written. Do not emit start/progress ahead of acceptance.
		select {
		case <-task.ready:
		case <-ctx.Done():
		}
		var files []string
		var err error
		if jobCtx.Err() != nil {
			err = jobCtx.Err()
		} else {
			send(task.requestID, "download.started", map[string]any{"jobId": task.jobID})
			files, err = Download(jobCtx, task.cfg, s.CookieRoot, task.start, func(p map[string]any) {
				p["jobId"] = task.jobID
				send(task.requestID, "download.progress", p)
			})
		}
		clearTaskCookies(task)
		cancel()
		s.mu.Lock()
		delete(s.running, task.jobID)
		s.mu.Unlock()
		if ctx.Err() != nil {
			continue
		}
		switch {
		case errors.Is(err, context.Canceled):
			send(task.requestID, "download.cancelled", map[string]any{"jobId": task.jobID})
		case err != nil && len(files) > 0:
			f := asFailure(err)
			send(task.requestID, "download.partial", map[string]any{"jobId": task.jobID, "files": files, "code": f.Code, "message": f.Message})
		case err != nil:
			f := asFailure(err)
			send(task.requestID, "download.failed", map[string]any{"jobId": task.jobID, "code": f.Code, "message": f.Message})
		default:
			send(task.requestID, "download.completed", map[string]any{"jobId": task.jobID, "files": files})
		}
	}
}

func (s *Server) currentConfig() (Config, error) {
	if s.ConfigPath != "" {
		cfg, err := LoadConfig(s.ConfigPath)
		if err != nil {
			return cfg, err
		}
		s.mu.Lock()
		s.Config = cfg
		s.mu.Unlock()
		return cfg, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.Config, nil
}

func (s *Server) Serve(in io.Reader, out io.Writer) error {
	ctx, stop := context.WithCancel(context.Background())
	defer func() {
		stop()
		s.mu.Lock()
		if s.cancel != nil {
			s.cancel()
		}
		for _, cancel := range s.running {
			cancel()
		}
		for i, task := range s.queue {
			clearTaskCookies(task)
			s.queue[i] = nil
		}
		s.queue = nil
		s.mu.Unlock()
		s.wg.Wait()
	}()
	w := &Writer{Out: out}
	send := func(id, kind string, payload any) {
		if w.Send(id, kind, payload) != nil {
			stop()
		}
	}
	for {
		data, err := ReadFrame(in)
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		var req Request
		if Decode(data, &req) != nil || req.Version != 1 || !safeID.MatchString(req.ID) {
			send("", "error", &Failure{"INVALID_REQUEST", "请求协议、版本或 ID 无效。"})
			continue
		}
		switch req.Type {
		case "host.status":
			var empty struct{}
			if Decode(req.Payload, &empty) != nil {
				send(req.ID, "error", &Failure{"INVALID_REQUEST", "状态请求字段无效。"})
				continue
			}
			cfg, err := s.currentConfig()
			if err != nil {
				send(req.ID, "error", asFailure(err))
				continue
			}
			send(req.ID, "host.status", cfg.Health())
		case "host.ytdlp.check", "host.ytdlp.update", "host.ytdlp.rollback":
			var p struct {
				Channel string `json:"channel"`
			}
			if Decode(req.Payload, &p) != nil || updateRepo(p.Channel) == "" || s.ConfigPath == "" {
				send(req.ID, "error", &Failure{"INVALID_REQUEST", "更新通道或配置无效。"})
				continue
			}
			s.mu.Lock()
			if s.hasDownloadsLocked() {
				s.mu.Unlock()
				send(req.ID, "error", &Failure{"BUSY", "请等待当前下载或工具操作完成。"})
				continue
			}
			duration := 15 * time.Minute
			if req.Type == "host.ytdlp.check" {
				duration = 45 * time.Second
			}
			updateCtx, cancel := context.WithTimeout(ctx, duration)
			s.activeID = "update-" + req.ID
			s.cancel = cancel
			s.mu.Unlock()
			s.wg.Add(1)
			go func(id, channel, action string) {
				defer s.wg.Done()
				defer cancel()
				installer := newToolInstaller(func(message string) { send(id, "tools.progress", map[string]string{"message": message}) })
				cfg, info, err := installer.updateYTDLP(updateCtx, s.ConfigPath, channel, action)
				s.mu.Lock()
				if err == nil {
					s.Config = cfg
				}
				s.activeID = ""
				s.cancel = nil
				s.mu.Unlock()
				if err != nil {
					send(id, "error", asFailure(err))
				} else {
					send(id, "ytdlp.status", YTDLPResult{Update: info, Health: cfg.Health()})
				}
			}(req.ID, p.Channel, strings.TrimPrefix(req.Type, "host.ytdlp."))
		case "host.tools.ensure":
			var empty struct{}
			if Decode(req.Payload, &empty) != nil || s.ConfigPath == "" {
				send(req.ID, "error", &Failure{"INVALID_REQUEST", "依赖安装请求无效。"})
				continue
			}
			s.mu.Lock()
			if s.hasDownloadsLocked() {
				s.mu.Unlock()
				send(req.ID, "error", &Failure{"BUSY", "已有任务正在执行。"})
				continue
			}
			setupCtx, cancel := context.WithTimeout(ctx, 15*time.Minute)
			s.activeID = "setup-" + req.ID
			s.cancel = cancel
			s.mu.Unlock()
			s.wg.Add(1)
			go func(id string) {
				defer s.wg.Done()
				defer cancel()
				cfg, err := EnsureTools(setupCtx, s.ConfigPath, func(message string) { send(id, "tools.progress", map[string]string{"message": message}) })
				s.mu.Lock()
				if err == nil {
					s.Config = cfg
				}
				s.activeID = ""
				s.cancel = nil
				s.mu.Unlock()
				if err != nil {
					send(id, "error", asFailure(err))
				} else {
					send(id, "host.status", cfg.Health())
				}
			}(req.ID)
		case "download.start":
			var start Start
			if Decode(req.Payload, &start) != nil {
				send(req.ID, "error", &Failure{"INVALID_REQUEST", "下载请求字段无效。"})
				continue
			}
			if err := Validate(&start); err != nil {
				send(req.ID, "error", asFailure(err))
				continue
			}
			cfg, err := s.currentConfig()
			if err != nil {
				send(req.ID, "error", asFailure(err))
				continue
			}
			var entropy [16]byte
			if _, err := rand.Read(entropy[:]); err != nil {
				send(req.ID, "error", &Failure{"INTERNAL_ERROR", "无法创建任务 ID。"})
				continue
			}
			jobID := hex.EncodeToString(entropy[:])
			task := &downloadTask{requestID: req.ID, jobID: jobID, start: start, cfg: cfg, ready: make(chan struct{})}
			s.mu.Lock()
			if s.activeID != "" {
				s.mu.Unlock()
				clearTaskCookies(task)
				send(req.ID, "error", &Failure{"BUSY", "请等待当前下载或工具操作完成。"})
				continue
			}
			if len(s.queue)+len(s.running) >= maxQueuedDownloads {
				s.mu.Unlock()
				clearTaskCookies(task)
				send(req.ID, "error", &Failure{"QUEUE_FULL", "下载队列已满，请等待任务完成或取消排队任务。"})
				continue
			}
			s.queue = append(s.queue, task)
			position := len(s.queue) + len(s.running)
			startWorker := s.workers < maxConcurrentDownloads
			if startWorker {
				s.workers++
			}
			s.mu.Unlock()
			send(req.ID, "download.accepted", map[string]any{"jobId": jobID, "url": start.URL, "status": "queued", "position": position})
			close(task.ready)
			if startWorker {
				s.wg.Add(1)
				go s.runDownloadQueue(ctx, send)
			}
		case "download.cancel":
			var p struct {
				JobID string `json:"jobId"`
			}
			if Decode(req.Payload, &p) != nil || !safeID.MatchString(p.JobID) {
				send(req.ID, "error", &Failure{"INVALID_REQUEST", "取消请求无效。"})
				continue
			}
			s.mu.Lock()
			cancel, running := s.running[p.JobID]
			var queued *downloadTask
			if running {
				cancel()
			} else {
				for i, task := range s.queue {
					if task.jobID == p.JobID {
						queued = task
						copy(s.queue[i:], s.queue[i+1:])
						s.queue[len(s.queue)-1] = nil
						s.queue = s.queue[:len(s.queue)-1]
						clearTaskCookies(task)
						break
					}
				}
			}
			s.mu.Unlock()
			if !running && queued == nil {
				send(req.ID, "error", &Failure{"JOB_NOT_FOUND", "任务不存在或已结束。"})
			} else {
				send(req.ID, "download.cancelling", map[string]any{"jobId": p.JobID})
				if queued != nil {
					send(queued.requestID, "download.cancelled", map[string]any{"jobId": p.JobID})
				}
			}
		default:
			send(req.ID, "error", &Failure{"INVALID_REQUEST", "未知消息类型。"})
		}
	}
}
