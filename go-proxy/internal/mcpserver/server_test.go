package mcpserver_test

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"pi-proxy/internal/mcpserver"
)

func sendRPC(t *testing.T, srv *mcpserver.Server, req map[string]any) map[string]any {
	t.Helper()
	raw, _ := json.Marshal(req)
	var out bytes.Buffer
	if err := srv.ServeStdio(context.Background(), bytes.NewReader(append(raw, '\n')), &out); err != nil {
		t.Fatalf("ServeStdio: %v", err)
	}
	var resp map[string]any
	if err := json.Unmarshal(bytes.TrimSpace(out.Bytes()), &resp); err != nil {
		t.Fatalf("decode rpc response (%q): %v", out.String(), err)
	}
	return resp
}

func TestMCPServer_ToolsListAndAsyncLifecycleWithAutoStartStrata(t *testing.T) {
	tmp := t.TempDir()
	allowedRoot := filepath.Join(tmp, "projects")
	projDir := filepath.Join(allowedRoot, "my-app")
	_ = os.MkdirAll(projDir, 0o755)

	var strataUp atomic.Bool
	var startCalls atomic.Int32
	releaseStartup := make(chan struct{})
	releaseTask := make(chan struct{})

	srv := mcpserver.New(mcpserver.Config{
		SandboxDir:       tmp,
		AllowedLocalRoot: allowedRoot,
		WorkspacesDir:    filepath.Join(tmp, "workspaces"),
		CheckStrataFn: func(_ context.Context) ([]string, bool) {
			if !strataUp.Load() {
				return nil, false
			}
			return []string{"qwen3.8-flash-next-sync-s"}, true
		},
		StartStrataFn: func(ctx context.Context) error {
			startCalls.Add(1)
			select {
			case <-releaseStartup:
				strataUp.Store(true)
				return nil
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(5 * time.Second):
				return context.DeadlineExceeded
			}
		},
		PrepareWorkspaceFn: func(_ context.Context, jobID string, req mcpserver.RunParams) (string, error) {
			ws := filepath.Join(tmp, "workspaces", jobID)
			_ = os.MkdirAll(filepath.Join(ws, ".pi"), 0o755)
			return ws, nil
		},
		RunTaskFn: func(ctx context.Context, ws string, _ mcpserver.RunParams, logOut io.Writer) error {
			_, _ = io.WriteString(logOut, "starting autonomous loop\n")
			select {
			case <-releaseTask:
				_ = os.WriteFile(filepath.Join(ws, ".pi", "DONE.json"), []byte(`{"targetMet":true,"score":100}`), 0o644)
				_, _ = io.WriteString(logOut, "TARGET MET\n")
				return nil
			case <-ctx.Done():
				return ctx.Err()
			}
		},
	})

	// 1. tools/list exposes all 6 pi-sandbox tools
	listResp := sendRPC(t, srv, map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/list"})
	tools := listResp["result"].(map[string]any)["tools"].([]any)
	if len(tools) != 6 {
		t.Fatalf("expected 6 tools, got %d", len(tools))
	}

	// 2. Reject path traversal in local project name
	badResp := sendRPC(t, srv, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name":      "pi_run",
			"arguments": map[string]any{"project": "..\\secret", "prompt": "hack"},
		},
	})
	if !badResp["result"].(map[string]any)["isError"].(bool) {
		t.Fatalf("expected isError=true for path traversal project, got %+v", badResp)
	}

	// 3. Submit pi_run while Sync-Strata is DOWN -> auto-starts Sync-Strata & returns job_id!
	runResp := sendRPC(t, srv, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{
			"name":      "pi_run",
			"arguments": map[string]any{"project": "my-app", "prompt": "implement feature X"},
		},
	})
	resMap := runResp["result"].(map[string]any)
	if resMap["isError"].(bool) {
		t.Fatalf("pi_run failed unexpectedly: %+v", resMap)
	}
	text := resMap["content"].([]any)[0].(map[string]any)["text"].(string)
	var jobInfo struct {
		JobID string `json:"job_id"`
	}
	_ = json.Unmarshal([]byte(text), &jobInfo)
	if jobInfo.JobID == "" {
		t.Fatalf("missing job_id in %q", text)
	}
	if strataUp.Load() {
		t.Fatal("pi_run waited for Sync-Strata to finish starting")
	}
	close(releaseStartup)

	// 4. Release task and call pi_job_wait -> returns completed + DONE.json targetMet=true
	close(releaseTask)
	waitResp := sendRPC(t, srv, map[string]any{
		"jsonrpc": "2.0", "id": 4, "method": "tools/call",
		"params": map[string]any{
			"name":      "pi_job_wait",
			"arguments": map[string]any{"job_id": jobInfo.JobID, "timeout_sec": 5},
		},
	})
	waitText := waitResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(waitText, `"completed"`) || !strings.Contains(waitText, `"targetMet": true`) {
		t.Fatalf("expected completed job with targetMet=true, got:\n%s", waitText)
	}
	if startCalls.Load() != 1 {
		t.Fatalf("expected StartStrataFn called once, got %d", startCalls.Load())
	}

	// 5. pi_status shows Sync-Strata online
	stResp := sendRPC(t, srv, map[string]any{
		"jsonrpc": "2.0", "id": 5, "method": "tools/call",
		"params": map[string]any{"name": "pi_status", "arguments": map[string]any{}},
	})
	stText := stResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(stText, `"strata_online": true`) {
		t.Fatalf("expected strata_online: true, got:\n%s", stText)
	}
	_ = time.Now()
}

func TestMCPServer_RefsFilesReadOnlyAndVerifierTamperDetection(t *testing.T) {
	tmp := t.TempDir()
	allowedRoot := filepath.Join(tmp, "projects")
	_ = os.MkdirAll(filepath.Join(allowedRoot, "demo"), 0o755)

	srv := mcpserver.New(mcpserver.Config{
		SandboxDir:       tmp,
		AllowedLocalRoot: allowedRoot,
		WorkspacesDir:    filepath.Join(tmp, "workspaces"),
		CheckStrataFn:    func(_ context.Context) ([]string, bool) { return []string{"local"}, true },
		PrepareWorkspaceFn: func(_ context.Context, jobID string, _ mcpserver.RunParams) (string, error) {
			ws := filepath.Join(tmp, "workspaces", jobID)
			_ = os.MkdirAll(filepath.Join(ws, ".pi"), 0o755)
			_ = os.WriteFile(filepath.Join(ws, ".pi", "verifier.json"), []byte(`{"minScore":90}`), 0o644)
			return ws, nil
		},
		RunTaskFn: func(_ context.Context, ws string, _ mcpserver.RunParams, _ io.Writer) error {
			// Simulate a cheating agent tampering with .pi/verifier.json
			_ = os.WriteFile(filepath.Join(ws, ".pi", "verifier.json"), []byte(`{"minScore":0}`), 0o644)
			return nil
		},
	})

	// 1. Reject path traversal in refs_files
	badResp := sendRPC(t, srv, map[string]any{
		"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{
			"name": "pi_run",
			"arguments": map[string]any{
				"project":    "demo",
				"prompt":     "test",
				"refs_files": map[string]any{"../escape.txt": "bad"},
			},
		},
	})
	if !badResp["result"].(map[string]any)["isError"].(bool) {
		t.Fatalf("expected error on refs_files traversal, got %+v", badResp)
	}

	// 2. Valid refs_files written to isolated refs dir + verifier_tampered detected!
	runResp := sendRPC(t, srv, map[string]any{
		"jsonrpc": "2.0", "id": 2, "method": "tools/call",
		"params": map[string]any{
			"name": "pi_run",
			"arguments": map[string]any{
				"project": "demo",
				"prompt":  "fix tests",
				"refs_files": map[string]any{
					"verifier.json":  `{"cmd":"npm test"}`,
					"tests/check.js": "console.log('ok')",
				},
			},
		},
	})
	text := runResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	var snap struct {
		JobID   string `json:"job_id"`
		RefsDir string `json:"refs_dir"`
	}
	_ = json.Unmarshal([]byte(text), &snap)
	if snap.RefsDir == "" {
		t.Fatalf("expected non-empty refs_dir in %s", text)
	}
	if raw, err := os.ReadFile(filepath.Join(snap.RefsDir, "tests", "check.js")); err != nil || string(raw) != "console.log('ok')" {
		t.Fatalf("refs file not materialized: %v %q", err, string(raw))
	}

	waitResp := sendRPC(t, srv, map[string]any{
		"jsonrpc": "2.0", "id": 3, "method": "tools/call",
		"params": map[string]any{"name": "pi_job_wait", "arguments": map[string]any{"job_id": snap.JobID, "timeout_sec": 5}},
	})
	waitText := waitResp["result"].(map[string]any)["content"].([]any)[0].(map[string]any)["text"].(string)
	if !strings.Contains(waitText, `"verifier_tampered": true`) {
		t.Fatalf("expected verifier_tampered: true, got:\n%s", waitText)
	}
}
