package proxy

import (
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"strconv"
	"strings"
	"testing"

	"pi-proxy/internal/binlog"
	"pi-proxy/internal/config"
)

// The caller's token stays here, and only Sync-Strata gets its key.
func TestProxySendsStrataKey(t *testing.T) {
	var got http.Header
	up := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got = r.Header.Clone()
		_, _ = io.WriteString(w, `{"data":[]}`)
	}))
	defer up.Close()
	u, _ := url.Parse(up.URL)
	port, _ := strconv.Atoi(u.Port())
	t.Setenv("STRATA_API_KEY", "strata-key")
	apiLog, err := binlog.NewLogger(filepath.Join(t.TempDir(), "api.bin"), 1<<20, 1)
	if err != nil {
		t.Fatal(err)
	}
	for backend, want := range map[string]string{"sync-strata": "Bearer strata-key", "llama-server": ""} {
		h := NewAPIHandler(ServerDeps{
			Cfg: config.NewStore(config.RuntimeConfig{
				Backend: backend, ProxyToken: "proxy-token",
				StrataPort: port, LlamaPort: port,
			}),
			APILog: apiLog,
		})
		req := httptest.NewRequest(http.MethodGet, "/v1/models", strings.NewReader(""))
		req.Header.Set("Authorization", "Bearer proxy-token")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK || got.Get("Authorization") != want {
			t.Errorf("%s: status %d, Authorization %q", backend, rec.Code, got.Get("Authorization"))
		}
	}
}
