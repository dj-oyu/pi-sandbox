package strata

import (
	"net"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// APIKey returns the key Sync-Strata asks for, or "" if it has none: STRATA_API_KEY, else the
// file the Sync-Strata launcher keeps (`sync key`). It is read every time, as the launcher may
// make or change the key while this process runs.
func APIKey() string {
	if key := strings.TrimSpace(os.Getenv("STRATA_API_KEY")); key != "" {
		return key
	}
	home := os.Getenv("SYNC_HOME")
	if home == "" {
		local := os.Getenv("LOCALAPPDATA")
		if runtime.GOOS != "windows" || local == "" {
			return ""
		}
		home = filepath.Join(local, "SyncStrata")
	}
	raw, err := os.ReadFile(filepath.Join(home, "run", "private", "api-key"))
	if err != nil {
		return ""
	}
	line, _, _ := strings.Cut(string(raw), "\n")
	return strings.TrimSpace(line)
}

// KeyFor returns the key to send to a backend at rawURL. Only Sync-Strata gets one, and the
// stored key never leaves this machine: another host needs STRATA_API_KEY to be set.
func KeyFor(backend, rawURL string) string {
	if backend != "sync-strata" {
		return ""
	}
	u, err := url.Parse(rawURL)
	if err != nil {
		return ""
	}
	host := u.Hostname()
	ip := net.ParseIP(host)
	if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
		return strings.TrimSpace(os.Getenv("STRATA_API_KEY"))
	}
	return APIKey()
}
