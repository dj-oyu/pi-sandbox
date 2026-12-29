package mcpserver

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestNotifyHookPostsReportToDoor(t *testing.T) {
	var gotAuth string
	var gotReport hookReport
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/hook" {
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
		}
		gotAuth = r.Header.Get("Authorization")
		if err := json.NewDecoder(r.Body).Decode(&gotReport); err != nil {
			t.Errorf("decode body: %v", err)
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer ts.Close()

	addr := strings.TrimPrefix(ts.URL, "http://")
	doorFile := filepath.Join(t.TempDir(), "hook.json")
	doorJSON, _ := json.Marshal(hookDoor{Addr: addr, Token: "test-secret"})
	if err := os.WriteFile(doorFile, doorJSON, 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("NODE_HOOK_FILE", doorFile)
	t.Setenv("PI_NOTIFY_DISABLE", "")

	s := New(Config{})
	s.notifyHook(JobSnapshot{
		JobID:   "pi-20261230-1",
		RepoURL: "https://github.com/dj-oyu/crosspoint-jp.git",
	}, "done", "Job completed (commit abc1234)")

	if gotAuth != "Bearer test-secret" {
		t.Fatalf("auth = %q, want Bearer test-secret", gotAuth)
	}
	if gotReport.Client != "pi-sandbox" || gotReport.Session != "pi-20261230-1" || gotReport.Label != "crosspoint-jp" || gotReport.Kind != "done" {
		t.Fatalf("unexpected report: %+v", gotReport)
	}
}
