package main

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"pi-proxy/internal/arena"
	"pi-proxy/internal/aws"
	"pi-proxy/internal/binlog"
	"pi-proxy/internal/config"
	"pi-proxy/internal/events"
	"pi-proxy/internal/health"
	"pi-proxy/internal/jobs"
	"pi-proxy/internal/lsp"
	"pi-proxy/internal/mcp"
	"pi-proxy/internal/mcpserver"
	"pi-proxy/internal/proxy"
	"pi-proxy/internal/strata"
)

func main() {
	if len(os.Args) > 1 && os.Args[1] == "export-logs" {
		runExportCLI(os.Args[2:])
		return
	}
	if len(os.Args) > 1 && os.Args[1] == "mcp-server" {
		runMCPServer()
		return
	}
	runServe()
}

func generateToken() string {
	b := make([]byte, 24)
	if _, err := rand.Read(b); err != nil {
		return fmt.Sprintf("pi-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(b)
}

func runMCPServer() {
	exeDir, _ := os.Executable()
	baseDir := envStr("PI_SANDBOX_DIR", filepath.Dir(exeDir))
	loadEnvLocal(filepath.Join(baseDir, ".env.local"))
	backend := envStr("PI_BACKEND", config.BackendLlamaServer)
	strataHost := envStr("STRATA_HOST", "127.0.0.1")
	strataPort := envInt("STRATA_PORT", 8080)
	llamaHost := envStr("LLAMA_SERVER_HOST", "127.0.0.1")
	llamaPort := envInt("LLAMA_SERVER_PORT", 8081)

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	proxyToken := os.Getenv("PI_PROXY_TOKEN")
	if proxyToken == "" {
		proxyToken = generateToken()
	}
	srv := mcpserver.New(mcpserver.Config{
		SandboxDir:       baseDir,
		Backend:          backend,
		StrataURL:        fmt.Sprintf("http://%s:%d", strataHost, strataPort),
		LlamaURL:         fmt.Sprintf("http://%s:%d", llamaHost, llamaPort),
		AllowedLocalRoot: os.Getenv("PI_ALLOWED_LOCAL_ROOT"),
		WorkspacesDir:    envStr("PI_WORKSPACES_DIR", filepath.Join(baseDir, "workspaces")),
		ProxyToken:       proxyToken,
		SyncLauncher:     os.Getenv("PI_SYNC_LAUNCHER"),
		LlamaExe:         os.Getenv("PI_LLAMA_EXE"),
		LlamaModelsDir:   os.Getenv("PI_LLAMA_MODELS_DIR"),
		LlamaModel:       os.Getenv("PI_LLAMA_MODEL"),
		LlamaDraftModel:  os.Getenv("PI_LLAMA_DRAFT_MODEL"),
		LlamaMmproj:      os.Getenv("PI_LLAMA_MMPROJ"),
		LlamaArgs:        os.Getenv("PI_LLAMA_ARGS"),
	})
	cleanup, err := startProxyRuntime(ctx, baseDir, proxyToken, true, false, srv)
	if err != nil {
		log.Printf("[pi-proxy] warning: resident proxy startup failed: %v", err)
	} else {
		defer cleanup()
	}
	if err := srv.ServeStdio(ctx, os.Stdin, os.Stdout); err != nil {
		log.Fatalf("mcp-server error: %v", err)
	}
}

func runExportCLI(args []string) {
	fs := flag.NewFlagSet("export-logs", flag.ExitOnError)
	file := fs.String("file", "", "Path to .bin log file")
	tail := fs.Int("tail", 0, "Number of trailing records (0 = all)")
	_ = fs.Parse(args)
	if *file == "" {
		log.Fatal("--file is required")
	}
	if _, err := binlog.ExportJSONL(*file, os.Stdout, *tail); err != nil {
		log.Fatalf("export failed: %v", err)
	}
}

func runServe() {
	exeDir, _ := os.Executable()
	baseDir := filepath.Dir(exeDir)
	loadEnvLocal(filepath.Join(baseDir, ".env.local"))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	trustLoopback := envStr("PI_ADMIN_TRUST_LOOPBACK", "false") == "true"
	cleanup, err := startProxyRuntime(ctx, baseDir, os.Getenv("PI_PROXY_TOKEN"), trustLoopback, true, nil)
	if err != nil {
		log.Fatalf("proxy startup: %v", err)
	}
	defer cleanup()

	<-ctx.Done()
	log.Println("[pi-proxy] shutting down")
}

func startProxyRuntime(ctx context.Context, baseDir, proxyToken string, trustLoopbackAdmin, fatalOnListenErr bool, piServer *mcpserver.Server) (func(), error) {
	logDir := envStr("PI_LOG_DIR", filepath.Join(baseDir, "logs"))
	allowlist := envStr("PI_ALLOWLIST", filepath.Join(baseDir, "allowlist.json"))

	maxBytes := int64(envInt("PI_MAX_LOG_BYTES", 10*1024*1024))
	maxFiles := envInt("PI_MAX_LOG_FILES", 5)

	apiLog, err := binlog.NewLogger(filepath.Join(logDir, "api-audit.bin"), maxBytes, maxFiles)
	if err != nil {
		return nil, fmt.Errorf("apiLog init: %w", err)
	}
	egressLog, err := binlog.NewLogger(filepath.Join(logDir, "egress.bin"), maxBytes, maxFiles)
	if err != nil {
		return nil, fmt.Errorf("egressLog init: %w", err)
	}
	ctrlLog, err := binlog.NewLogger(filepath.Join(logDir, "control.bin"), maxBytes, maxFiles)
	if err != nil {
		return nil, fmt.Errorf("ctrlLog init: %w", err)
	}

	cfg := config.NewStore(config.RuntimeConfig{
		BindHost:           envStr("PI_PROXY_BIND", "0.0.0.0"),
		APIPort:            envInt("PI_API_PROXY_PORT", 18080),
		EgressPort:         envInt("PI_EGRESS_PROXY_PORT", 18888),
		Backend:            envStr("PI_BACKEND", config.BackendLlamaServer),
		StrataHost:         envStr("STRATA_HOST", "127.0.0.1"),
		StrataPort:         envInt("STRATA_PORT", 8080),
		LlamaHost:          envStr("LLAMA_SERVER_HOST", "127.0.0.1"),
		LlamaPort:          envInt("LLAMA_SERVER_PORT", 8081),
		StrataConcurrency:  envInt("PI_STRATA_CONCURRENCY", 1),
		ProxyToken:         proxyToken,
		TrustLoopbackAdmin: trustLoopbackAdmin,
		Workspace:          os.Getenv("PI_WORKSPACE"),
		LogDir:             logDir,
		SessionsDir:        envStr("PI_SESSIONS_DIR", filepath.Join(logDir, "sessions")),
		MaxLogBytes:        maxBytes,
		MaxLogFiles:        maxFiles,
		AllowlistPath:      allowlist,
		AutoHealEnabled:    envStr("PI_AUTO_HEAL", "true") == "true",
		HealthIntervalSec:  envInt("PI_HEALTH_INTERVAL_SEC", 10),
		MaxCommandWorkers:  envInt("PI_MAX_CMD_WORKERS", 4),
		GHExe:              envStr("GH_EXE", "gh"),
		ESPProfile:         envStr("ESP_IDF_PROFILE", findDefaultESPProfile()),
		AWSEmuPort:         envInt("PI_AWS_EMU_PORT", 0),
		AWSEmuTargetPort:   envInt("PI_AWS_EMU_TARGET_PORT", 9297),
		AWSEmuCAPath:       os.Getenv("PI_AWS_EMU_CA"),
		AWSEmuContainer:    os.Getenv("PI_AWS_EMU_CONTAINER"),
		SaaSConfigPath:     envStr("PI_SAAS_CONFIG", filepath.Join(logDir, "saas-config.json")),
		SaaSBaseURL:        os.Getenv("PI_SAAS_BASE_URL"),
		SaaSModel:          os.Getenv("PI_SAAS_MODEL"),
		SaaSAPIKey:         os.Getenv("PI_SAAS_API_KEY"),
	})

	c := cfg.Get()
	hub := events.NewHub()
	if piServer != nil {
		piServer.SetOnJobsChanged(func() { hub.Publish("pi_jobs", nil) })
	}
	apiLog.SetOnWrite(func(rec map[string]any) { hub.Publish("log", map[string]any{"stream": "api-audit", "record": rec}) })
	egressLog.SetOnWrite(func(rec map[string]any) { hub.Publish("log", map[string]any{"stream": "egress", "record": rec}) })
	ctrlLog.SetOnWrite(func(rec map[string]any) { hub.Publish("log", map[string]any{"stream": "control", "record": rec}) })

	strataQueue := strata.NewQueue(c.StrataConcurrency)
	strataQueue.SetOnChange(func(items []strata.QueueItem) { hub.Publish("strata_queue", map[string]any{"items": items}) })
	runner := jobs.NewRunner(c.MaxCommandWorkers)
	runner.SetOnChange(func(j jobs.Job) { hub.Publish("job", j) })
	monitor := health.NewMonitor(cfg, ctrlLog)
	monitor.SetOnChange(func(targets []health.Target) { hub.Publish("health", map[string]any{"targets": targets}) })
	arenaSvc := arena.NewService(cfg, ctrlLog, strataQueue)
	arenaSvc.SetHub(hub)
	arenaSvc.SetRunner(runner)
	lspMgr := lsp.NewManager()
	mcpMgr := mcp.NewManager(envStr("PI_MCP_CONFIG", filepath.Join(logDir, "mcp-servers.json")))

	if c.AWSEmuPort > 0 {
		codeRoot := filepath.Join(filepath.Dir(logDir), ".aws-emulator", "lambda-code")
		bridge := aws.NewBridge(cfg, apiLog, codeRoot)
		addr := fmt.Sprintf("%s:%d", c.BindHost, c.AWSEmuPort)
		go func() {
			log.Printf("[pi-proxy] aws-emulator+lambda bridge listening on %s -> https://127.0.0.1:%d", addr, c.AWSEmuTargetPort)
			if err := http.ListenAndServe(addr, bridge); err != nil {
				log.Printf("aws bridge stopped: %v", err)
			}
		}()
		if c.AWSEmuContainer != "" {
			emuDir := filepath.Dir(filepath.Dir(c.AWSEmuCAPath))
			monitor.Register(health.Target{
				Name:          "aws-emulator",
				ContainerName: c.AWSEmuContainer,
				HealthURL:     fmt.Sprintf("https://127.0.0.1:%d/__admin/health", c.AWSEmuTargetPort),
				CAPath:        c.AWSEmuCAPath,
				RestartArgs: []string{
					"run", "-d", "--rm", "--name", c.AWSEmuContainer, "-m", "512M",
					"-p", fmt.Sprintf("127.0.0.1:%d:%d", c.AWSEmuTargetPort, c.AWSEmuTargetPort),
					"-v", fmt.Sprintf("%s:/home/emulator/.aws/emulator:rw", emuDir),
					"aws-emulator:latest", "-b", "0.0.0.0", "-p", strconv.Itoa(c.AWSEmuTargetPort), "-t", "off", "-a", "off",
				},
			})
		}
	}

	monitor.Start(ctx)

	apiHandler := proxy.NewAPIHandler(proxy.ServerDeps{
		Cfg: cfg, APILog: apiLog, EgressLog: egressLog, CtrlLog: ctrlLog,
		Runner: runner, Monitor: monitor, Arena: arenaSvc, Hub: hub, LSP: lspMgr, MCP: mcpMgr, StrataQueue: strataQueue,
		PiServer: piServer,
	})
	egressHandler := proxy.NewEgressHandler(cfg, egressLog)

	apiSrv := &http.Server{
		Addr:    fmt.Sprintf("%s:%d", c.BindHost, c.APIPort),
		Handler: apiHandler,
	}
	egressSrv := &http.Server{
		Addr:    fmt.Sprintf("%s:%d", c.BindHost, c.EgressPort),
		Handler: egressHandler,
	}

	go func() {
		cur := cfg.Get()
		log.Printf("[pi-proxy] API/Control proxy listening on %s -> %s (%s) (UI: /admin/ui)", apiSrv.Addr, cur.ActiveBackendURL(), cur.ActiveBackend())
		if err := apiSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			if fatalOnListenErr {
				log.Fatalf("api server: %v", err)
			}
			log.Printf("[pi-proxy] api server error: %v", err)
		}
	}()
	go func() {
		log.Printf("[pi-proxy] Allowlist egress proxy listening on %s", egressSrv.Addr)
		if err := egressSrv.ListenAndServe(); err != nil && err != http.ErrServerClosed {
			if fatalOnListenErr {
				log.Fatalf("egress server: %v", err)
			}
			log.Printf("[pi-proxy] egress server error: %v", err)
		}
	}()

	cleanup := func() {
		shutCtx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		_ = apiSrv.Shutdown(shutCtx)
		_ = egressSrv.Shutdown(shutCtx)
		mcpMgr.Shutdown()
		lspMgr.Shutdown()
	}
	return cleanup, nil
}

func envStr(k, def string) string {
	if v := os.Getenv(k); v != "" {
		return v
	}
	return def
}

// loadEnvLocal loads KEY=VALUE pairs from an optional local override file
// without overwriting environment variables that are already set.
func loadEnvLocal(path string) {
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer func() { _ = f.Close() }()
	sc := bufio.NewScanner(f)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		k, v, ok := strings.Cut(line, "=")
		if !ok {
			continue
		}
		k = strings.TrimSpace(k)
		if k == "" || os.Getenv(k) != "" {
			continue
		}
		v = strings.TrimSpace(v)
		if len(v) >= 2 && ((v[0] == '"' && v[len(v)-1] == '"') || (v[0] == '\'' && v[len(v)-1] == '\'')) {
			v = v[1 : len(v)-1]
		}
		_ = os.Setenv(k, v)
	}
}

func envInt(k string, def int) int {
	if v := os.Getenv(k); v != "" {
		if n, err := strconv.Atoi(v); err == nil {
			return n
		}
	}
	return def
}

func findDefaultESPProfile() string {
	sysDrive := envStr("SystemDrive", "C:")
	matches, err := filepath.Glob(filepath.Join(sysDrive+string(os.PathSeparator), "Espressif", "tools", "Microsoft.*.PowerShell_profile.ps1"))
	if err == nil && len(matches) > 0 {
		return matches[0]
	}
	return ""
}
