package mcpserver

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestStrataStartFindsSiblingWindowsLauncher(t *testing.T) {
	pwsh, err := exec.LookPath("pwsh")
	if err != nil {
		t.Skip("PowerShell is unavailable")
	}
	root := t.TempDir()
	launcher := filepath.Join(root, "sync-strata", "app", "launcher", "sync.cmd")
	if err := os.MkdirAll(filepath.Dir(launcher), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(launcher, []byte("@echo off\r\necho %*\r\necho \"%SYNC_HOME%\"\r\necho \"%TMPDIR%\"\r\nexit /b 0\r\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", filepath.Dir(pwsh))
	t.Setenv("SYNC_HOME", "")
	s := New(Config{SandboxDir: filepath.Join(root, "pi-sandbox")})
	stateDir := filepath.Join(s.cfg.WorkspacesDir, ".sync-strata")
	if err := os.MkdirAll(stateDir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(stateDir, "settings.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	cmd, err := s.strataStartCommand(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	out, err := cmd.CombinedOutput()
	want := "up --api-only --host 127.0.0.1\n\"" + stateDir + "\"\n\"" + filepath.Join(stateDir, "tmp") + "\""
	if err != nil || strings.TrimSpace(strings.ReplaceAll(string(out), "\r\n", "\n")) != want {
		t.Fatalf("unexpected launcher result: %v (%q)", err, out)
	}
}
