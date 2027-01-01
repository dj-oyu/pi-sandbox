package strata

import (
	"os"
	"path/filepath"
	"testing"
)

func TestKeyFor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("SYNC_HOME", home)
	t.Setenv("STRATA_API_KEY", "")
	const local = "http://127.0.0.1:8080"
	if got := KeyFor("sync-strata", local); got != "" {
		t.Fatalf("no key stored, got %q", got)
	}
	file := filepath.Join(home, "run", "private", "api-key")
	if err := os.MkdirAll(filepath.Dir(file), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(file, []byte("stored\r\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	check := func(backend, url, want string) {
		t.Helper()
		if got := KeyFor(backend, url); got != want {
			t.Errorf("%s %s: got %q, want %q", backend, url, got, want)
		}
	}
	check("sync-strata", local, "stored")
	check("sync-strata", "http://localhost:8080/v1/models", "stored")
	check("sync-strata", "http://192.0.2.1:8080", "")
	check("llama-server", local, "")
	t.Setenv("STRATA_API_KEY", "given")
	check("sync-strata", local, "given")
	check("sync-strata", "http://192.0.2.1:8080", "given")
	check("llama-server", local, "")
}
