package main

import (
	"os"
	"path/filepath"
	"testing"
)

func TestLoadEnvLocalDoesNotOverrideExisting(t *testing.T) {
	dir := t.TempDir()
	envFile := filepath.Join(dir, ".env.local")
	content := "# comment\nPI_TEST_LOAD_A=from_file\nPI_TEST_LOAD_B=\"quoted value\"\nPI_TEST_EXISTING=from_file\n"
	if err := os.WriteFile(envFile, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PI_TEST_LOAD_A", "")
	t.Setenv("PI_TEST_LOAD_B", "")
	t.Setenv("PI_TEST_EXISTING", "already_set")

	loadEnvLocal(envFile)

	if got := os.Getenv("PI_TEST_LOAD_A"); got != "from_file" {
		t.Fatalf("PI_TEST_LOAD_A = %q, want %q", got, "from_file")
	}
	if got := os.Getenv("PI_TEST_LOAD_B"); got != "quoted value" {
		t.Fatalf("PI_TEST_LOAD_B = %q, want %q", got, "quoted value")
	}
	if got := os.Getenv("PI_TEST_EXISTING"); got != "already_set" {
		t.Fatalf("PI_TEST_EXISTING = %q, want %q", got, "already_set")
	}
}
