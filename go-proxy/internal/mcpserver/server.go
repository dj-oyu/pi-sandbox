package mcpserver

import (
	"bufio"
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"pi-proxy/internal/strata"
)

type Config struct {
	SandboxDir       string
	Backend          string // "sync-strata" (default) | "llama-server"
	StrataURL        string
	LlamaURL         string
	AllowedLocalRoot string
	WorkspacesDir    string
	ProxyToken       string
	SyncLauncher     string
	LlamaExe         string
	LlamaModelsDir   string
	LlamaModel       string
	LlamaDraftModel  string
	LlamaMmproj      string
	LlamaArgs        string

	// Injectable hooks for tests (nil uses real host commands)
	CheckStrataFn      func(ctx context.Context) ([]string, bool)
	StartStrataFn      func(ctx context.Context) error
	PrepareWorkspaceFn func(ctx context.Context, jobID string, req RunParams) (string, error)
	RunTaskFn          func(ctx context.Context, workspace string, req RunParams, logOut io.Writer) error
	PushBranchFn       func(ctx context.Context, workspace, branchName string) (string, error)
}

type RunParams struct {
	RepoURL     string            `json:"repo_url,omitempty"`
	Branch      string            `json:"branch,omitempty"`
	Project     string            `json:"project,omitempty"`
	Prompt      string            `json:"prompt"`
	RefsFiles   map[string]string `json:"refs_files,omitempty"`
	Image       string            `json:"image,omitempty"`
	Model       string            `json:"model,omitempty"`
	Backend     string            `json:"backend,omitempty"`
	Profile     string            `json:"profile,omitempty"`
	EnableDream bool              `json:"enable_dream,omitempty"`
}

type JobStatus string

const (
	JobQueued     JobStatus = "queued"
	JobRunning    JobStatus = "running"
	JobCancelling JobStatus = "cancelling"
	JobCompleted  JobStatus = "completed"
	JobFailed     JobStatus = "failed"
	JobCancelled  JobStatus = "cancelled"
)

func (s JobStatus) IsTerminal() bool {
	return s == JobCompleted || s == JobFailed || s == JobCancelled
}

type JobSnapshot struct {
	JobID            string          `json:"job_id"`
	Status           JobStatus       `json:"status"`
	Workspace        string          `json:"workspace"`
	RefsDir          string          `json:"refs_dir,omitempty"`
	RepoURL          string          `json:"repo_url,omitempty"`
	Project          string          `json:"project,omitempty"`
	Model            string          `json:"model,omitempty"`
	Profile          string          `json:"profile"`
	QueuedAt         time.Time       `json:"queued_at"`
	StartedAt        time.Time       `json:"started_at,omitzero"`
	FinishedAt       time.Time       `json:"finished_at,omitempty"`
	CommitSHA        string          `json:"commit_sha,omitempty"`
	DoneJSON         json.RawMessage `json:"done_json,omitempty"`
	VerifierTampered bool            `json:"verifier_tampered,omitempty"`
	LogTail          string          `json:"log_tail,omitempty"`
	Error            string          `json:"error,omitempty"`
}

// QueueItem is the console view and omits workspace paths and job logs.
type QueueItem struct {
	ID        string    `json:"id"`
	Status    JobStatus `json:"status"`
	Profile   string    `json:"profile"`
	QueuedAt  time.Time `json:"queuedAt"`
	StartedAt time.Time `json:"startedAt,omitzero"`
}

type ringLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
	max int
}

func (r *ringLog) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.buf.Write(p)
	if r.max > 0 && r.buf.Len() > r.max {
		excess := r.buf.Len() - r.max
		r.buf.Next(excess)
	}
	return len(p), nil
}

func (r *ringLog) Tail(maxBytes int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	b := r.buf.Bytes()
	if maxBytes > 0 && len(b) > maxBytes {
		b = b[len(b)-maxBytes:]
	}
	return string(b)
}

type jobEntry struct {
	mu       sync.Mutex
	snap     JobSnapshot
	logs     *ringLog
	cancel   context.CancelFunc
	doneCh   chan struct{}
	doneOnce sync.Once
}

func (j *jobEntry) snapshot() JobSnapshot {
	j.mu.Lock()
	s := j.snap
	ws := s.Workspace
	j.mu.Unlock()

	s.LogTail = j.logs.Tail(8192)
	if ws != "" {
		if raw, err := os.ReadFile(filepath.Join(ws, ".pi", "DONE.json")); err == nil && json.Valid(raw) {
			s.DoneJSON = json.RawMessage(bytes.TrimSpace(raw))
		}
	}
	return s
}

func (j *jobEntry) finish(status JobStatus, commitSHA string, verifierTampered bool, errMsg string) {
	j.mu.Lock()
	if j.snap.Status.IsTerminal() {
		j.mu.Unlock()
		return
	}
	if j.snap.Status == JobCancelling {
		status, errMsg = JobCancelled, "cancelled by pi_job_cancel"
	}
	j.snap.Status = status
	j.snap.CommitSHA = commitSHA
	j.snap.VerifierTampered = verifierTampered
	j.snap.Error = errMsg
	j.snap.FinishedAt = time.Now()
	j.mu.Unlock()
	j.doneOnce.Do(func() { close(j.doneCh) })
}

func (j *jobEntry) start() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.snap.Status != JobQueued {
		return false
	}
	j.snap.Status = JobRunning
	j.snap.StartedAt = time.Now()
	return true
}

func (j *jobEntry) requestCancel() {
	j.mu.Lock()
	defer j.mu.Unlock()
	switch j.snap.Status {
	case JobQueued:
		j.cancel()
		j.snap.Status = JobCancelled
		j.snap.Error = "cancelled before start"
		j.snap.FinishedAt = time.Now()
		j.doneOnce.Do(func() { close(j.doneCh) })
	case JobRunning:
		j.snap.Status = JobCancelling
		j.cancel()
	}
}

type Server struct {
	cfg           Config
	mu            sync.RWMutex
	jobs          map[string]*jobEntry
	nextJob       atomic.Uint64
	strataStartup chan struct{}
	pending       []func()
	draining      bool
	onJobsChanged func()
}

// SetOnJobsChanged connects notifications before the transport starts accepting requests.
func (s *Server) SetOnJobsChanged(notify func()) {
	s.onJobsChanged = notify
}

func (s *Server) notifyJobsChanged() {
	if s.onJobsChanged != nil {
		s.onJobsChanged()
	}
}

func (s *Server) QueueItems() []QueueItem {
	s.mu.RLock()
	defer s.mu.RUnlock()
	active := make([]QueueItem, 0)
	history := make([]QueueItem, 0)
	for _, entry := range s.jobs {
		entry.mu.Lock()
		item := QueueItem{
			ID: entry.snap.JobID, Status: entry.snap.Status, Profile: entry.snap.Profile,
			QueuedAt: entry.snap.QueuedAt, StartedAt: entry.snap.StartedAt,
		}
		entry.mu.Unlock()
		if item.Status.IsTerminal() {
			history = append(history, item)
		} else {
			active = append(active, item)
		}
	}
	sort.Slice(active, func(i, j int) bool {
		if (active[i].Status == JobQueued) != (active[j].Status == JobQueued) {
			return active[i].Status != JobQueued
		}
		return active[i].QueuedAt.Before(active[j].QueuedAt)
	})
	sort.Slice(history, func(i, j int) bool { return history[j].QueuedAt.Before(history[i].QueuedAt) })
	return append(active, history[:min(20, len(history))]...)
}

func New(cfg Config) *Server {
	cfg.Backend = normalizeBackend(cfg.Backend)
	if cfg.StrataURL == "" {
		cfg.StrataURL = "http://127.0.0.1:8080"
	}
	if cfg.LlamaURL == "" {
		cfg.LlamaURL = "http://127.0.0.1:8081"
	}
	if cfg.WorkspacesDir == "" && cfg.SandboxDir != "" {
		cfg.WorkspacesDir = filepath.Join(cfg.SandboxDir, "workspaces")
	}
	return &Server{
		cfg:           cfg,
		jobs:          make(map[string]*jobEntry),
		strataStartup: make(chan struct{}, 1),
	}
}

func normalizeBackend(b string) string {
	switch strings.ToLower(strings.TrimSpace(b)) {
	case "sync-strata", "strata":
		return "sync-strata"
	default:
		return "llama-server"
	}
}

func (s *Server) backendURL(backend string) string {
	if normalizeBackend(backend) == "llama-server" {
		return s.cfg.LlamaURL
	}
	return s.cfg.StrataURL
}

func (s *Server) activeBackend(override string) string {
	if strings.TrimSpace(override) != "" {
		return normalizeBackend(override)
	}
	return normalizeBackend(s.cfg.Backend)
}

func (s *Server) ServeStdio(ctx context.Context, in io.Reader, out io.Writer) error {
	scanner := bufio.NewScanner(in)
	scanner.Buffer(make([]byte, 0, 64*1024), 4*1024*1024)
	var writeMu sync.Mutex

	for scanner.Scan() {
		line := bytes.TrimSpace(scanner.Bytes())
		if len(line) == 0 {
			continue
		}
		var req struct {
			JSONRPC string          `json:"jsonrpc"`
			ID      json.RawMessage `json:"id,omitempty"`
			Method  string          `json:"method"`
			Params  json.RawMessage `json:"params,omitempty"`
		}
		if err := json.Unmarshal(line, &req); err != nil {
			continue
		}
		if len(req.ID) == 0 || string(req.ID) == "null" {
			continue
		}

		resp := s.handleRPC(ctx, req.ID, req.Method, req.Params)
		raw, _ := json.Marshal(resp)
		writeMu.Lock()
		_, err := out.Write(append(raw, '\n'))
		writeMu.Unlock()
		if err != nil {
			return err
		}
	}
	return scanner.Err()
}

func (s *Server) handleRPC(ctx context.Context, id json.RawMessage, method string, params json.RawMessage) map[string]any {
	switch method {
	case "initialize":
		return okResp(id, map[string]any{
			"protocolVersion": "2025-03-26",
			"capabilities":    map[string]any{"tools": map[string]any{}},
			"serverInfo":      map[string]any{"name": "pi-sandbox", "version": "0.1.0"},
		})
	case "ping":
		return okResp(id, map[string]any{})
	case "resources/list":
		return okResp(id, map[string]any{"resources": []any{}})
	case "tools/list":
		return okResp(id, map[string]any{"tools": toolSchemas()})
	case "tools/call":
		var p struct {
			Name      string          `json:"name"`
			Arguments json.RawMessage `json:"arguments"`
		}
		if err := json.Unmarshal(params, &p); err != nil {
			return errResp(id, -32602, "invalid params")
		}
		text, isErr := s.callTool(ctx, p.Name, p.Arguments)
		return okResp(id, map[string]any{
			"content": []map[string]any{{"type": "text", "text": text}},
			"isError": isErr,
		})
	default:
		return errResp(id, -32601, "method not found: "+method)
	}
}

func (s *Server) callTool(ctx context.Context, name string, rawArgs json.RawMessage) (string, bool) {
	switch name {
	case "pi_status":
		backend := s.activeBackend("")
		models, online := s.checkBackend(ctx, backend)
		jobs := s.listJobs()
		queued, running := 0, 0
		for _, job := range jobs {
			switch job.Status {
			case JobQueued:
				queued++
			case JobRunning, JobCancelling:
				running++
			}
		}
		raw, _ := json.MarshalIndent(map[string]any{
			"backend":            backend,
			"backend_url":        s.backendURL(backend),
			"backend_online":     online,
			"backend_models":     models,
			"strata_online":      online,
			"strata_models":      models,
			"allowed_local_root": s.cfg.AllowedLocalRoot,
			"jobs_count":         len(jobs),
			"jobs_queued":        queued,
			"jobs_running":       running,
			"job_concurrency":    1,
			"jobs":               jobs,
		}, "", "  ")
		return string(raw), false

	case "pi_run":
		var p RunParams
		if err := json.Unmarshal(rawArgs, &p); err != nil {
			return "invalid arguments: " + err.Error(), true
		}
		snap, err := s.startJob(ctx, p)
		if err != nil {
			return err.Error(), true
		}
		raw, _ := json.MarshalIndent(snap, "", "  ")
		return string(raw), false

	case "pi_job_status":
		var p struct {
			JobID string `json:"job_id"`
		}
		_ = json.Unmarshal(rawArgs, &p)
		if p.JobID == "" {
			raw, _ := json.MarshalIndent(map[string]any{"jobs": s.listJobs()}, "", "  ")
			return string(raw), false
		}
		j, ok := s.getJob(p.JobID)
		if !ok {
			return "job not found: " + p.JobID, true
		}
		raw, _ := json.MarshalIndent(j.snapshot(), "", "  ")
		return string(raw), false

	case "pi_job_wait":
		var p struct {
			JobID      string `json:"job_id"`
			TimeoutSec int    `json:"timeout_sec"`
		}
		if err := json.Unmarshal(rawArgs, &p); err != nil || p.JobID == "" {
			return "job_id is required", true
		}
		j, ok := s.getJob(p.JobID)
		if !ok {
			return "job not found: " + p.JobID, true
		}
		timeout := time.Duration(p.TimeoutSec) * time.Second
		if timeout <= 0 {
			timeout = 30 * time.Second
		}
		if timeout > 60*time.Second {
			timeout = 60 * time.Second
		}
		timer := time.NewTimer(timeout)
		defer timer.Stop()
		select {
		case <-j.doneCh:
		case <-timer.C:
		case <-ctx.Done():
		}
		raw, _ := json.MarshalIndent(j.snapshot(), "", "  ")
		return string(raw), false

	case "pi_job_cancel":
		var p struct {
			JobID string `json:"job_id"`
		}
		if err := json.Unmarshal(rawArgs, &p); err != nil || p.JobID == "" {
			return "job_id is required", true
		}
		j, ok := s.getJob(p.JobID)
		if !ok {
			return "job not found: " + p.JobID, true
		}
		j.requestCancel()
		s.notifyJobsChanged()
		raw, _ := json.MarshalIndent(j.snapshot(), "", "  ")
		return string(raw), false

	case "pi_job_push":
		var p struct {
			JobID      string `json:"job_id"`
			BranchName string `json:"branch_name"`
		}
		if err := json.Unmarshal(rawArgs, &p); err != nil || p.JobID == "" {
			return "job_id is required", true
		}
		j, ok := s.getJob(p.JobID)
		if !ok {
			return "job not found: " + p.JobID, true
		}
		snap := j.snapshot()
		if !snap.Status.IsTerminal() {
			return "job has not finished; wait for completion before pushing", true
		}
		branch := p.BranchName
		if branch == "" {
			branch = "pi/" + snap.JobID
		}
		sha, err := s.pushBranch(ctx, snap.Workspace, branch)
		if err != nil {
			return "git push failed: " + err.Error(), true
		}
		raw, _ := json.MarshalIndent(map[string]any{
			"job_id":     snap.JobID,
			"branch":     branch,
			"commit_sha": sha,
			"pushed":     true,
		}, "", "  ")
		return string(raw), false

	default:
		return "unknown tool: " + name, true
	}
}

func (s *Server) startJob(ctx context.Context, p RunParams) (JobSnapshot, error) {
	if strings.TrimSpace(p.Prompt) == "" {
		return JobSnapshot{}, errors.New("prompt is required")
	}
	switch p.Profile {
	case "":
		p.Profile = "default"
	case "default", "aws-emulator":
	default:
		return JobSnapshot{}, errors.New("profile must be default or aws-emulator")
	}
	if p.RepoURL == "" && p.Project == "" {
		return JobSnapshot{}, errors.New("either repo_url or project is required")
	}
	if p.RepoURL != "" && !strings.HasPrefix(p.RepoURL, "https://") && !strings.HasPrefix(p.RepoURL, "git@") {
		return JobSnapshot{}, errors.New("repo_url must start with https:// or git@")
	}
	if p.Project != "" {
		if _, err := s.resolveLocalProject(p.Project); err != nil {
			return JobSnapshot{}, err
		}
	}

	jobID := fmt.Sprintf("pi-%s-%d", time.Now().Format("20060102-150405"), s.nextJob.Add(1))
	ws, err := s.prepareWorkspace(ctx, jobID, p)
	if err != nil {
		return JobSnapshot{}, fmt.Errorf("prepare workspace: %w", err)
	}
	refsDir, err := s.prepareRefsDir(jobID, p.RefsFiles)
	if err != nil {
		return JobSnapshot{}, fmt.Errorf("prepare refs_files: %w", err)
	}
	initialVerifierHash := fileSHA256(filepath.Join(ws, ".pi", "verifier.json"))

	model := p.Model
	if model == "" {
		model = "auto"
	}
	jobCtx, cancel := context.WithCancel(context.Background())
	entry := &jobEntry{
		snap: JobSnapshot{
			JobID:     jobID,
			Status:    JobQueued,
			Workspace: ws,
			RefsDir:   refsDir,
			RepoURL:   p.RepoURL,
			Project:   p.Project,
			Model:     model,
			Profile:   p.Profile,
			QueuedAt:  time.Now(),
		},
		logs:   &ringLog{max: 128 * 1024},
		cancel: cancel,
		doneCh: make(chan struct{}),
	}

	run := func() {
		if !entry.start() {
			return
		}
		defer cancel()
		s.notifyJobsChanged()
		defer s.notifyJobsChanged()
		go s.notifyHook(entry.snapshot(), "running", "pi-sandbox job started")
		backend := s.activeBackend(p.Backend)
		cleanupBackend, err := s.ensureBackendReady(jobCtx, backend, entry.logs)
		if cleanupBackend != nil {
			defer cleanupBackend()
		}
		if err == nil {
			err = s.runTask(jobCtx, ws, refsDir, p, entry.logs)
		}
		sha := gitHeadSHA(ws)
		tampered := initialVerifierHash != "" && fileSHA256(filepath.Join(ws, ".pi", "verifier.json")) != initialVerifierHash
		if err != nil {
			if errors.Is(err, context.Canceled) || jobCtx.Err() != nil {
				entry.finish(JobCancelled, sha, tampered, "cancelled")
				go s.notifyHook(entry.snapshot(), "closed", "pi-sandbox job cancelled")
				return
			}
			entry.finish(JobFailed, sha, tampered, err.Error())
			go s.notifyHook(entry.snapshot(), "failed", "pi-sandbox job failed: "+err.Error())
			return
		}
		entry.finish(JobCompleted, sha, tampered, "")
		summary := "pi-sandbox job completed"
		if len(sha) >= 7 {
			summary += " (" + sha[:7] + ")"
		}
		go s.notifyHook(entry.snapshot(), "done", summary)
	}

	snap := entry.snapshot()
	s.mu.Lock()
	s.jobs[jobID] = entry
	s.pending = append(s.pending, run)
	if !s.draining {
		s.draining = true
		go s.drainJobs()
	}
	s.mu.Unlock()
	s.notifyJobsChanged()
	return snap, nil
}

func (s *Server) drainJobs() {
	for {
		s.mu.Lock()
		if len(s.pending) == 0 {
			s.pending = nil
			s.draining = false
			s.mu.Unlock()
			return
		}
		run := s.pending[0]
		s.pending[0] = nil
		s.pending = s.pending[1:]
		s.mu.Unlock()
		run()
	}
}

func (s *Server) resolveLocalProject(project string) (string, error) {
	if s.cfg.AllowedLocalRoot == "" {
		return "", errors.New("local project mode disabled (PI_ALLOWED_LOCAL_ROOT not set)")
	}
	if strings.Contains(project, "..") || filepath.IsAbs(project) || strings.ContainsAny(project, `/\`) {
		return "", fmt.Errorf("invalid project name (must be a direct folder name under allowed root): %s", project)
	}
	rootAbs, err := filepath.Abs(s.cfg.AllowedLocalRoot)
	if err != nil {
		return "", err
	}
	cand := filepath.Join(rootAbs, project)
	if !strings.HasPrefix(cand, rootAbs+string(os.PathSeparator)) {
		return "", errors.New("project path escapes allowed root")
	}
	fi, err := os.Stat(cand)
	if err != nil || !fi.IsDir() {
		return "", fmt.Errorf("project directory not found: %s", project)
	}
	return cand, nil
}

func (s *Server) checkBackend(ctx context.Context, backend string) ([]string, bool) {
	if s.cfg.CheckStrataFn != nil {
		return s.cfg.CheckStrataFn(ctx)
	}
	reqCtx, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, strings.TrimRight(s.backendURL(backend), "/")+"/v1/models", nil)
	if err != nil {
		return nil, false
	}
	if key := strata.KeyFor(backend, req.URL.String()); key != "" {
		req.Header.Set("Authorization", "Bearer "+key)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		return nil, false
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		return nil, false
	}
	var payload struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&payload); err != nil {
		return nil, false
	}
	var models []string
	for _, m := range payload.Data {
		if m.ID != "" {
			models = append(models, m.ID)
		}
	}
	return models, len(models) > 0
}

func (s *Server) ensureBackendReady(ctx context.Context, backend string, logOut io.Writer) (func(), error) {
	if _, ok := s.checkBackend(ctx, backend); ok {
		return nil, nil
	}
	label := "Sync-Strata"
	if backend == "llama-server" {
		label = "llama-server"
	}
	_, _ = fmt.Fprintf(logOut, "Waiting for %s startup\n", label)
	select {
	case s.strataStartup <- struct{}{}:
		defer func() { <-s.strataStartup }()
	case <-ctx.Done():
		return nil, ctx.Err()
	}
	if _, ok := s.checkBackend(ctx, backend); ok {
		return nil, nil
	}
	startCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	var cleanup func()
	if s.cfg.StartStrataFn != nil {
		if err := s.cfg.StartStrataFn(startCtx); err != nil {
			return nil, fmt.Errorf("auto-start %s failed: %w", label, err)
		}
	} else if backend == "llama-server" {
		var err error
		cleanup, err = s.startLlamaServer(ctx, logOut)
		if err != nil {
			return nil, err
		}
	} else {
		cmd, err := s.strataStartCommand(startCtx)
		if err != nil {
			return nil, err
		}
		cmd.Stdout, cmd.Stderr = logOut, logOut
		if err := cmd.Run(); err != nil {
			if startCtx.Err() != nil {
				return nil, fmt.Errorf("Sync-Strata startup: %w", startCtx.Err())
			}
			return nil, fmt.Errorf("sync up --api-only failed: %w", err)
		}
	}
	deadline := time.Now().Add(180 * time.Second)
	for time.Now().Before(deadline) {
		if _, ok := s.checkBackend(ctx, backend); ok {
			return cleanup, nil
		}
		select {
		case <-ctx.Done():
			if cleanup != nil {
				cleanup()
			}
			return nil, ctx.Err()
		case <-time.After(time.Second):
		}
	}
	if cleanup != nil {
		cleanup()
	}
	return nil, fmt.Errorf("%s did not become ready within 180s", label)
}

func (s *Server) startLlamaServer(ctx context.Context, logOut io.Writer) (func(), error) {
	modelsDir := strings.TrimSpace(s.cfg.LlamaModelsDir)
	if modelsDir == "" && s.cfg.SandboxDir != "" {
		modelsDir = filepath.Join(s.cfg.SandboxDir, "models")
	}
	modelPath := strings.TrimSpace(s.cfg.LlamaModel)
	if modelPath == "" && modelsDir != "" {
		if matches, err := filepath.Glob(filepath.Join(modelsDir, "*.gguf")); err == nil {
			sort.Strings(matches)
			for _, m := range matches {
				low := strings.ToLower(filepath.Base(m))
				if strings.HasPrefix(low, "dflash") || strings.HasPrefix(low, "mmproj") {
					continue
				}
				modelPath = m
				break
			}
		}
	}
	if modelPath == "" {
		return nil, fmt.Errorf("llama-server is not running at %s; start it with .\\start-llama-server.ps1 or set PI_LLAMA_MODEL / PI_LLAMA_MODELS_DIR", s.cfg.LlamaURL)
	}
	exe := strings.TrimSpace(s.cfg.LlamaExe)
	if exe == "" {
		if p, err := exec.LookPath("llama-server"); err == nil {
			exe = p
		} else if runtime.GOOS == "windows" && s.cfg.SandboxDir != "" {
			sibling := filepath.Join(filepath.Dir(s.cfg.SandboxDir), "llama.cpp", "llama-server.exe")
			if _, err := os.Stat(sibling); err == nil {
				exe = sibling
			}
		}
	}
	if exe == "" {
		exe = "llama-server"
	}
	host, port := "127.0.0.1", "8081"
	if u, err := url.Parse(s.cfg.LlamaURL); err == nil {
		if h := u.Hostname(); h != "" {
			host = h
		}
		if p := u.Port(); p != "" {
			port = p
		}
	}
	args := []string{"-m", modelPath, "--host", host, "--port", port}
	if strings.TrimSpace(s.cfg.LlamaArgs) != "" {
		args = append(args, strings.Fields(s.cfg.LlamaArgs)...)
	} else {
		args = append(args, "-ngl", "99", "-fa", "on", "-c", "65536", "--cache-type-k", "q8_0", "--cache-type-v", "q8_0", "--jinja", "-np", "1", "-b", "2048", "-ub", "512")
		// Attach mmproj only when explicitly configured via PI_LLAMA_MMPROJ (keep VRAM headroom for pi-sandbox runs).
		if mmprojPath := strings.TrimSpace(s.cfg.LlamaMmproj); mmprojPath != "" {
			args = append(args, "--mmproj", mmprojPath)
		}
		draftPath := strings.TrimSpace(s.cfg.LlamaDraftModel)
		if draftPath == "" {
			for _, dir := range []string{filepath.Dir(modelPath), modelsDir} {
				if dir == "" {
					continue
				}
				if drafts, err := filepath.Glob(filepath.Join(dir, "dflash*.gguf")); err == nil && len(drafts) > 0 {
					sort.Strings(drafts)
					draftPath = drafts[0]
					break
				}
			}
		}
		if draftPath != "" {
			args = append(args, "-md", draftPath, "--spec-type", "draft-dflash", "--spec-draft-n-max", "15")
		}
	}
	cmd := exec.CommandContext(ctx, exe, args...)
	cmd.Stdout, cmd.Stderr = logOut, logOut
	if err := cmd.Start(); err != nil {
		return nil, fmt.Errorf("failed to start llama-server (%s): %w", exe, err)
	}
	go func() { _ = cmd.Wait() }()
	cleanup := func() {
		if cmd.Process != nil {
			_ = cmd.Process.Kill()
		}
	}
	return cleanup, nil
}

func (s *Server) strataStartCommand(ctx context.Context) (*exec.Cmd, error) {
	launcher := s.cfg.SyncLauncher
	if launcher == "" && runtime.GOOS == "windows" {
		// The gateway process may have started before the launcher was added to PATH.
		for _, candidate := range []string{
			"sync.cmd", "sync.exe",
			filepath.Join(filepath.Dir(s.cfg.SandboxDir), "sync-strata", "app", "launcher", "sync.cmd"),
		} {
			if path, err := exec.LookPath(candidate); err == nil {
				launcher = path
				break
			}
		}
		if launcher == "" {
			return nil, errors.New("Sync-Strata launcher not found; set PI_SYNC_LAUNCHER to its full path")
		}
	}
	if launcher == "" {
		launcher = "sync"
	}
	env := os.Environ()
	if key := strata.APIKey(); key != "" {
		// The engine may run from another SYNC_HOME (below), which would have a key of its own.
		env = append(env, "STRATA_API_KEY="+key)
	}
	if os.Getenv("SYNC_HOME") == "" && s.cfg.WorkspacesDir != "" {
		// Keep writable engine state separate from the desktop profile when provisioned.
		stateDir := filepath.Join(s.cfg.WorkspacesDir, ".sync-strata")
		if info, err := os.Stat(filepath.Join(stateDir, "settings.json")); err == nil && !info.IsDir() {
			tempDir := filepath.Join(stateDir, "tmp")
			if err := os.MkdirAll(tempDir, 0o700); err != nil {
				return nil, fmt.Errorf("prepare Sync-Strata temporary directory: %w", err)
			}
			// Python checks TMPDIR before the desktop account's temporary directory.
			env = append(env, "SYNC_HOME="+stateDir, "TMPDIR="+tempDir)
		}
	}
	// Only this machine uses an engine started here, so --host overrides the lan_api setting.
	if ext := filepath.Ext(launcher); runtime.GOOS == "windows" &&
		(strings.EqualFold(ext, ".cmd") || strings.EqualFold(ext, ".bat")) {
		cmd := exec.CommandContext(ctx, "pwsh", "-NoProfile", "-NonInteractive", "-Command",
			"& $env:PI_SYNC_LAUNCHER up --api-only --host 127.0.0.1; exit $LASTEXITCODE")
		cmd.Env = append(env, "PI_SYNC_LAUNCHER="+launcher)
		return cmd, nil
	}
	cmd := exec.CommandContext(ctx, launcher, "up", "--api-only", "--host", "127.0.0.1")
	cmd.Env = env
	return cmd, nil
}

func (s *Server) prepareWorkspace(ctx context.Context, jobID string, p RunParams) (string, error) {
	if s.cfg.PrepareWorkspaceFn != nil {
		return s.cfg.PrepareWorkspaceFn(ctx, jobID, p)
	}
	if err := os.MkdirAll(s.cfg.WorkspacesDir, 0o755); err != nil {
		return "", err
	}
	ws := filepath.Join(s.cfg.WorkspacesDir, jobID)
	if p.RepoURL != "" {
		args := []string{"clone", "--depth", "1"}
		if p.Branch != "" {
			args = append(args, "--branch", p.Branch)
		}
		args = append(args, p.RepoURL, ws)
		cmd := exec.CommandContext(ctx, "git", args...)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git clone failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return ws, nil
	}
	// Local project: create isolated git worktree if it is a git repo
	localDir, err := s.resolveLocalProject(p.Project)
	if err != nil {
		return "", err
	}
	if _, err := os.Stat(filepath.Join(localDir, ".git")); err == nil {
		branch := "pi/" + jobID
		cmd := exec.CommandContext(ctx, "git", "-C", localDir, "worktree", "add", "-b", branch, ws)
		if out, err := cmd.CombinedOutput(); err != nil {
			return "", fmt.Errorf("git worktree add failed: %w (%s)", err, strings.TrimSpace(string(out)))
		}
		return ws, nil
	}
	return localDir, nil
}

func (s *Server) prepareRefsDir(jobID string, files map[string]string) (string, error) {
	if len(files) == 0 {
		return "", nil
	}
	refsRoot, err := filepath.Abs(filepath.Join(s.cfg.WorkspacesDir, jobID+".refs"))
	if err != nil {
		return "", err
	}
	if err := os.MkdirAll(refsRoot, 0o755); err != nil {
		return "", err
	}
	for rel, content := range files {
		clean := filepath.Clean(rel)
		if clean == "." || clean == "" || filepath.IsAbs(clean) || strings.HasPrefix(clean, "..") || strings.Contains(clean, ":") {
			return "", fmt.Errorf("invalid refs_files path: %q", rel)
		}
		dest := filepath.Join(refsRoot, clean)
		if !strings.HasPrefix(dest, refsRoot+string(os.PathSeparator)) {
			return "", fmt.Errorf("refs_files path escapes refs dir: %q", rel)
		}
		if err := os.MkdirAll(filepath.Dir(dest), 0o755); err != nil {
			return "", err
		}
		if err := os.WriteFile(dest, []byte(content), 0o644); err != nil {
			return "", err
		}
	}
	return refsRoot, nil
}

func fileSHA256(path string) string {
	raw, err := os.ReadFile(path)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

func (s *Server) runTask(ctx context.Context, workspace, refsDir string, p RunParams, logOut io.Writer) error {
	if s.cfg.RunTaskFn != nil {
		return s.cfg.RunTaskFn(ctx, workspace, p, logOut)
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	promptFile := filepath.Join(s.cfg.WorkspacesDir, filepath.Base(workspace)+".prompt.md")
	if err := os.WriteFile(promptFile, []byte(p.Prompt), 0o600); err != nil {
		return err
	}
	defer func() { _ = os.Remove(promptFile) }()
	modelsFile, err := os.CreateTemp(s.cfg.WorkspacesDir, filepath.Base(workspace)+".models-*.json")
	if err != nil {
		return fmt.Errorf("create job models file: %w", err)
	}
	defer func() { _ = os.Remove(modelsFile.Name()) }()
	cancelFile := modelsFile.Name() + ".cancel"
	defer func() { _ = os.Remove(cancelFile) }()
	if err := modelsFile.Close(); err != nil {
		return fmt.Errorf("close job models file: %w", err)
	}

	script := filepath.Join(s.cfg.SandboxDir, "run-pi.ps1")
	args := []string{
		"-NoProfile", "-ExecutionPolicy", "Bypass", "-File", script,
		"-Workspace", workspace,
		"-PromptFile", promptFile,
		"-RuntimeModelsPath", modelsFile.Name(),
		"-ContainerName", filepath.Base(workspace),
		"-CancelFile", cancelFile,
		"-NonInteractive",
		"-GitHubToken", "", // Never pass GITHUB_TOKEN into the container!
	}
	if refsDir != "" {
		args = append(args, "-RefsDir", refsDir)
	}
	if p.Image != "" {
		args = append(args, "-Image", p.Image)
	}
	if p.Model != "" {
		args = append(args, "-Model", p.Model)
	}
	backend := s.activeBackend(p.Backend)
	args = append(args, "-Backend", backend, "-BackendUrl", s.backendURL(backend), "-NoAutoStart")
	if p.Profile == "aws-emulator" {
		args = append(args, "-JobProfile", p.Profile)
	}
	if p.EnableDream {
		args = append(args, "-EnableDream")
	}

	cmd := exec.Command("pwsh", args...)
	// Strip GitHub tokens from child environment as defense-in-depth
	for _, kv := range os.Environ() {
		upper := strings.ToUpper(kv)
		if strings.HasPrefix(upper, "GITHUB_TOKEN=") || strings.HasPrefix(upper, "GH_TOKEN=") {
			continue
		}
		if s.cfg.ProxyToken != "" && strings.HasPrefix(upper, "PI_PROXY_TOKEN=") {
			continue
		}
		cmd.Env = append(cmd.Env, kv)
	}
	if s.cfg.ProxyToken != "" {
		cmd.Env = append(cmd.Env, "PI_PROXY_TOKEN="+s.cfg.ProxyToken)
	}
	cmd.Stdout = logOut
	cmd.Stderr = logOut
	runnerDone := make(chan struct{})
	cancelDone := make(chan struct{})
	cancelWatch := context.AfterFunc(ctx, func() {
		defer close(cancelDone)
		if err := os.WriteFile(cancelFile, nil, 0o600); err != nil {
			_, _ = fmt.Fprintf(logOut, "Could not signal launcher cancellation: %v\n", err)
		}
		// The launcher owns the container. Let it exit after WSL stops the container
		// so a cancelled job cannot leave GPU work running behind the next job.
		s.stopJobContainer(filepath.Base(workspace), runnerDone)
	})
	err = cmd.Run()
	close(runnerDone)
	if !cancelWatch() {
		<-cancelDone
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return err
}

func (s *Server) stopJobContainer(name string, runnerDone <-chan struct{}) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-runnerDone:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
			// Before wslc has created the container, a stop may report not found.
			_ = exec.CommandContext(ctx, "wslc", "container", "stop", "--time", "3", name).Run()
			cancel()
		}
	}
}

func (s *Server) pushBranch(ctx context.Context, workspace, branchName string) (string, error) {
	if s.cfg.PushBranchFn != nil {
		return s.cfg.PushBranchFn(ctx, workspace, branchName)
	}
	cmd := exec.CommandContext(ctx, "git", "-C", workspace, "push", "origin", "HEAD:refs/heads/"+branchName)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("%w (%s)", err, strings.TrimSpace(string(out)))
	}
	return gitHeadSHA(workspace), nil
}

func gitHeadSHA(workspace string) string {
	out, err := exec.Command("git", "-C", workspace, "rev-parse", "HEAD").Output()
	if err != nil {
		return ""
	}
	return strings.TrimSpace(string(out))
}

func (s *Server) getJob(id string) (*jobEntry, bool) {
	s.mu.RLock()
	j, ok := s.jobs[id]
	s.mu.RUnlock()
	return j, ok
}

func (s *Server) listJobs() []JobSnapshot {
	s.mu.RLock()
	entries := make([]*jobEntry, 0, len(s.jobs))
	for _, e := range s.jobs {
		entries = append(entries, e)
	}
	s.mu.RUnlock()
	out := make([]JobSnapshot, 0, len(entries))
	for _, e := range entries {
		out = append(out, e.snapshot())
	}
	sort.Slice(out, func(i, j int) bool { return out[i].JobID < out[j].JobID })
	return out
}

func okResp(id json.RawMessage, result any) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "result": result}
}

func errResp(id json.RawMessage, code int, msg string) map[string]any {
	return map[string]any{"jsonrpc": "2.0", "id": id, "error": map[string]any{"code": code, "message": msg}}
}

func toolSchemas() []map[string]any {
	return []map[string]any{
		{
			"name":        "pi_status",
			"description": "Check local LLM backend (sync-strata or llama-server) status, loaded models, and active pi-sandbox autonomous jobs.",
			"inputSchema": map[string]any{"type": "object", "properties": map[string]any{}},
		},
		{
			"name":        "pi_run",
			"description": "Queue an autonomous pi-sandbox job on the local GPU LLM backend. One job runs at a time, in submission order. Returns job_id immediately.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"repo_url":     map[string]any{"type": "string", "description": "GitHub repository URL (https:// or git@) to clone into an isolated workspace"},
					"branch":       map[string]any{"type": "string", "description": "Optional branch to checkout"},
					"project":      map[string]any{"type": "string", "description": "Optional local project folder name under PI_ALLOWED_LOCAL_ROOT (isolated via git worktree)"},
					"prompt":       map[string]any{"type": "string", "description": "Autonomous task prompt (runs .pi/verifier.json self-improvement loop if present)"},
					"refs_files":   map[string]any{"type": "object", "additionalProperties": map[string]any{"type": "string"}, "description": "Optional map of relative path -> content mounted read-only at /refs (prevents reward hacking and keeps repo clean)"},
					"image":        map[string]any{"type": "string", "description": "Container image (default: pi-sandbox:latest, or pi-sandbox-web:latest)"},
					"model":        map[string]any{"type": "string", "description": "Model ID (default: auto = loaded backend model)"},
					"backend":      map[string]any{"type": "string", "enum": []string{"sync-strata", "llama-server"}, "description": "Optional backend override (defaults to PI_BACKEND or sync-strata)"},
					"profile":      map[string]any{"type": "string", "enum": []string{"default", "aws-emulator"}, "default": "default", "description": "Job startup profile. aws-emulator starts a job-local emulator and stops it before the next job."},
					"enable_dream": map[string]any{"type": "boolean", "description": "Enable Dream self-consolidation harness"},
				},
				"required": []string{"prompt"},
			},
		},
		{
			"name":        "pi_job_wait",
			"description": "Long-poll wait (up to 60s) for a pi_run job to complete; returns status, .pi/DONE.json, commit_sha, and recent logs.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job_id":      map[string]any{"type": "string"},
					"timeout_sec": map[string]any{"type": "integer", "description": "Wait timeout in seconds (1..60, default 30)"},
				},
				"required": []string{"job_id"},
			},
		},
		{
			"name":        "pi_job_status",
			"description": "Inspect current status and log tail of a pi_run job (or list all jobs if job_id omitted).",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
			},
		},
		{
			"name":        "pi_job_cancel",
			"description": "Cancel a running pi_run autonomous job.",
			"inputSchema": map[string]any{
				"type":       "object",
				"properties": map[string]any{"job_id": map[string]any{"type": "string"}},
				"required":   []string{"job_id"},
			},
		},
		{
			"name":        "pi_job_push",
			"description": "Push completed job commits from the host side (never exposing GitHub tokens to the container) to branch pi/<job_id>.",
			"inputSchema": map[string]any{
				"type": "object",
				"properties": map[string]any{
					"job_id":      map[string]any{"type": "string"},
					"branch_name": map[string]any{"type": "string", "description": "Optional target branch (default: pi/<job_id>)"},
				},
				"required": []string{"job_id"},
			},
		},
	}
}
