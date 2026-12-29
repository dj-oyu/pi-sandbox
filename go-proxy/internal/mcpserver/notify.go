package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"
)

type hookDoor struct {
	Addr  string `json:"addr"`
	Token string `json:"token"`
}

type hookReport struct {
	Client  string `json:"client"`
	Session string `json:"session"`
	Label   string `json:"label"`
	Kind    string `json:"kind"`
	Text    string `json:"text"`
}

func hookDoorPath() string {
	if p := strings.TrimSpace(os.Getenv("NODE_HOOK_FILE")); p != "" {
		return p
	}
	home, err := os.UserHomeDir()
	if err != nil || home == "" {
		return ""
	}
	return filepath.Join(home, ".mcp-node-agent", "hook.json")
}

func jobLabel(s JobSnapshot) string {
	if strings.TrimSpace(s.Project) != "" {
		return strings.TrimSpace(s.Project)
	}
	if u := strings.TrimRight(strings.TrimSpace(s.RepoURL), "/"); u != "" {
		if idx := strings.LastIndexAny(u, "/:"); idx >= 0 && idx+1 < len(u) {
			u = u[idx+1:]
		}
		return strings.TrimSuffix(u, ".git")
	}
	return "pi-sandbox"
}

func (s *Server) notifyHook(snap JobSnapshot, kind, text string) {
	if os.Getenv("PI_NOTIFY_DISABLE") == "1" {
		return
	}
	doorPath := hookDoorPath()
	if doorPath == "" {
		return
	}
	raw, err := os.ReadFile(doorPath)
	if err != nil {
		return
	}
	var door hookDoor
	if err := json.Unmarshal(raw, &door); err != nil || door.Addr == "" || door.Token == "" {
		return
	}
	if len(text) > 260 {
		text = text[:257] + "..."
	}
	body, err := json.Marshal(hookReport{
		Client:  "pi-sandbox",
		Session: snap.JobID,
		Label:   jobLabel(snap),
		Kind:    kind,
		Text:    text,
	})
	if err != nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "http://"+door.Addr+"/hook", bytes.NewReader(body))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+door.Token)
	resp, err := http.DefaultClient.Do(req)
	if err == nil && resp != nil {
		_ = resp.Body.Close()
	}
}
