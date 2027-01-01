param(
    [Parameter(Mandatory = $false)]
    [string]$Workspace = (Get-Location).Path,

    [Parameter(Mandatory = $false)]
    [string]$RefsDir = "",

    [Parameter(Mandatory = $false)]
    [string]$GitHubToken = $env:GITHUB_TOKEN,

    [Parameter(Mandatory = $false)]
    [string]$Image = "pi-sandbox:latest",

    [Parameter(Mandatory = $false)]
    [string]$Model = "auto",

    [Parameter(Mandatory = $false)]
    [ValidateSet("auto", "sync-strata", "llama-server")]
    [string]$Backend = "auto",

    [Parameter(Mandatory = $false)]
    [string]$BackendUrl = "",

    [Parameter(Mandatory = $false)]
    [string]$ShmSize = "",

    [Parameter(Mandatory = $false)]
    [string]$Prompt = "",

    [Parameter(Mandatory = $false)]
    [string]$PromptFile = "",

    [Parameter(Mandatory = $false)]
    [string]$RuntimeModelsPath = "",

    [string]$ContainerName = "",

    [string]$CancelFile = "",

    [ValidateSet("default", "aws-emulator")]
    [string]$JobProfile = "default",

    [Parameter(Mandatory = $false)]
    [switch]$NonInteractive,

    [Parameter(Mandatory = $false)]
    [switch]$WithAwsEmulator,

    [Parameter(Mandatory = $false)]
    [switch]$UpdateAwsEmulator,

    [Parameter(Mandatory = $false)]
    [switch]$EnableDream,

    [Parameter(Mandatory = $false)]
    [switch]$NoAutoStart,

    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$PiArgs
)

$ErrorActionPreference = "Stop"
if ($JobProfile -eq "aws-emulator" -and ($ContainerName -notmatch '^pi-[A-Za-z0-9-]{1,56}$' -or -not $RuntimeModelsPath -or $WithAwsEmulator)) {
    throw "The aws-emulator job profile requires an MCP container name and runtime directory."
}
function Stop-IfCancelled {
    if ($CancelFile -and (Test-Path -LiteralPath $CancelFile)) { exit 130 }
}
function Stop-JobEmulator([string]$Name) {
    $reported = $false
    while ($true) {
        & wslc container stop --time 5 $Name *> $null
        $list = & wslc container ls --quiet --filter "name=^$Name$" 2>$null
        if ($LASTEXITCODE -eq 0 -and -not $list) {
            Write-Host "[pi-sandbox] AWS Emulator stopped: $Name" -ForegroundColor Yellow
            return
        }
        if (-not $reported) {
            Write-Host "[pi-sandbox] Waiting for AWS Emulator shutdown: $Name" -ForegroundColor Yellow
            $reported = $true
        }
        Start-Sleep -Seconds 1
    }
}
$SandboxDir = $PSScriptRoot
# Load optional gitignored .env.local without overriding explicit env vars
$envLocal = Join-Path $SandboxDir ".env.local"
if (Test-Path -LiteralPath $envLocal) {
    Get-Content -LiteralPath $envLocal -Encoding UTF8 | ForEach-Object {
        $line = $_.Trim()
        if (-not $line -or $line.StartsWith("#")) { return }
        $idx = $line.IndexOf("=")
        if ($idx -le 0) { return }
        $k = $line.Substring(0, $idx).Trim()
        $v = $line.Substring($idx + 1).Trim().Trim('"').Trim("'")
        if (-not [Environment]::GetEnvironmentVariable($k, "Process")) {
            [Environment]::SetEnvironmentVariable($k, $v, "Process")
        }
    }
}
if (-not $RefsDir) {
    $RefsDir = Join-Path $SandboxDir "refs"
}
$LogsDir = Join-Path $SandboxDir "logs"
$SessionsDir = Join-Path $LogsDir "sessions"
$PiConfigDir = Join-Path $SandboxDir "pi-config"

New-Item -ItemType Directory -Force -Path $Workspace | Out-Null
New-Item -ItemType Directory -Force -Path $RefsDir | Out-Null
New-Item -ItemType Directory -Force -Path $SessionsDir | Out-Null
New-Item -ItemType Directory -Force -Path (Join-Path $PiConfigDir "skills") | Out-Null
New-Item -ItemType Directory -Force -Path (Join-Path $PiConfigDir "extensions") | Out-Null

# Ensure pi-proxy.exe is built
$proxyExe = Join-Path $SandboxDir "pi-proxy.exe"
if (-not (Test-Path $proxyExe)) {
    Write-Host "[pi-sandbox] Building pi-proxy.exe via wslc..." -ForegroundColor Cyan
    $goDir = Join-Path $SandboxDir "go-proxy"
    & wslc run --rm -u root -w /src --entrypoint sh -v "${goDir}:/src:rw" -v "${SandboxDir}:/out:rw" pi-sandbox:latest -c "GOOS=windows GOARCH=amd64 go build -o /out/pi-proxy.exe ."
    if ($LASTEXITCODE -ne 0) {
        throw "Failed to build pi-proxy.exe"
    }
}

# Detect WSL vEthernet host IP dynamically so it survives Windows reboots
$wslIp = (Get-NetIPAddress -AddressFamily IPv4 -ErrorAction SilentlyContinue |
    Where-Object { $_.InterfaceAlias -like "*WSL*" } |
    Select-Object -First 1 -ExpandProperty IPAddress)
if (-not $wslIp) {
    $wslIp = "127.0.0.1"
}

# Resolve active backend (default: llama-server; overridable via -Backend or PI_BACKEND)
$explicitBackend = $Backend -ne "auto"
if ($Backend -eq "auto") {
    $envBackend = if ($env:PI_BACKEND) { $env:PI_BACKEND.ToLower().Trim() } else { "llama-server" }
    if ($envBackend -in @("sync-strata", "strata")) {
        $Backend = "sync-strata"
    } else {
        $Backend = "llama-server"
    }
}
if (-not $BackendUrl) {
    if ($env:PI_BACKEND_URL) {
        $BackendUrl = $env:PI_BACKEND_URL.TrimEnd('/')
    } elseif ($Backend -eq "llama-server") {
        $lh = if ($env:LLAMA_SERVER_HOST) { $env:LLAMA_SERVER_HOST } else { "127.0.0.1" }
        $lp = if ($env:LLAMA_SERVER_PORT) { $env:LLAMA_SERVER_PORT } else { "8081" }
        $BackendUrl = "http://${lh}:$lp"
    } else {
        $sh = if ($env:STRATA_HOST) { $env:STRATA_HOST } else { "127.0.0.1" }
        $sp = if ($env:STRATA_PORT) { $env:STRATA_PORT } else { "8080" }
        $BackendUrl = "http://${sh}:$sp"
    }
}
$BackendUrl = $BackendUrl.TrimEnd('/')
$backendLabel = if ($Backend -eq "llama-server") { "llama-server" } else { "Sync-Strata" }

# The key Sync-Strata asks for: STRATA_API_KEY, else the one its launcher keeps (`sync key`).
# The same rules as go-proxy/internal/strata/key.go: the stored key only goes to this machine.
function Get-StrataKey([string]$Url) {
    if ($env:STRATA_API_KEY) { return $env:STRATA_API_KEY.Trim() }
    if ($Backend -ne "sync-strata" -or -not ([uri]$Url).IsLoopback) { return "" }
    $syncHome = if ($env:SYNC_HOME) { $env:SYNC_HOME } else { Join-Path $env:LOCALAPPDATA "SyncStrata" }
    $file = Join-Path $syncHome "run\private\api-key"
    if (-not (Test-Path -LiteralPath $file)) { return "" }
    return "$(Get-Content -LiteralPath $file -TotalCount 1)".Trim()
}

function Test-BackendOnline([string]$Url) {
    $headers = @{}
    if ($Backend -eq "sync-strata") {
        $key = Get-StrataKey $Url
        if ($key) { $headers["Authorization"] = "Bearer $key" }
    }
    try {
        $r = Invoke-RestMethod -Uri "$Url/v1/models" -Headers $headers -TimeoutSec 2 -ErrorAction Stop
        if ($r.data -and $r.data[0].id) { return $r.data[0].id }
        return "__ok__"
    } catch {
        return $null
    }
}

$startedBackendProc = $null
$startedBackendKind = ""
$startedSyncLauncher = ""

$detectedModel = Test-BackendOnline $BackendUrl
if (-not $detectedModel -and -not $NoAutoStart) {
    Stop-IfCancelled
    if ($Backend -eq "llama-server") {
        $llamaScript = Join-Path $SandboxDir "start-llama-server.ps1"
        if (-not (Test-Path -LiteralPath $llamaScript)) {
            throw "start-llama-server.ps1 not found: $llamaScript"
        }
        $bu = [uri]$BackendUrl
        $llamaOutLog = Join-Path $LogsDir "llama-server.out.log"
        $llamaErrLog = Join-Path $LogsDir "llama-server.err.log"
        Write-Host "[pi-sandbox] $backendLabel is not running at $BackendUrl; starting automatically..." -ForegroundColor Yellow
        $startedBackendProc = Start-Process -FilePath "pwsh" `
            -ArgumentList @("-NoProfile", "-ExecutionPolicy", "Bypass", "-File", $llamaScript, "-HostAddr", $bu.Host, "-Port", "$($bu.Port)", "-NoMmproj") `
            -PassThru -WindowStyle Hidden `
            -RedirectStandardOutput $llamaOutLog `
            -RedirectStandardError $llamaErrLog
        $startedBackendKind = "llama-server"
    } else {
        $syncLauncher = $env:PI_SYNC_LAUNCHER
        if (-not $syncLauncher) {
            foreach ($cand in @("sync.cmd", "sync.exe", (Join-Path (Split-Path -Parent $SandboxDir) "sync-strata\app\launcher\sync.cmd"))) {
                $found = Get-Command $cand -ErrorAction SilentlyContinue
                if ($found) { $syncLauncher = $found.Source; break }
                if (Test-Path -LiteralPath $cand) { $syncLauncher = $cand; break }
            }
        }
        if (-not $syncLauncher) {
            throw "Sync-Strata launcher not found; set PI_SYNC_LAUNCHER or start Sync-Strata manually."
        }
        Write-Host "[pi-sandbox] $backendLabel is not running at $BackendUrl; starting automatically via $syncLauncher..." -ForegroundColor Yellow
        # Only pi uses this engine: --host keeps it off the LAN whatever the lan_api setting says.
        & $syncLauncher up --api-only --host 127.0.0.1
        if ($LASTEXITCODE -ne 0) {
            throw "Sync-Strata auto-start failed (exit $LASTEXITCODE)."
        }
        $startedBackendKind = "sync-strata"
        $startedSyncLauncher = $syncLauncher
    }

    $deadline = [DateTime]::UtcNow.AddSeconds(180)
    while ([DateTime]::UtcNow -lt $deadline) {
        Stop-IfCancelled
        if ($startedBackendProc -and $startedBackendProc.HasExited) {
            throw "$backendLabel exited unexpectedly during startup (code $($startedBackendProc.ExitCode)). Check $LogsDir\llama-server.err.log"
        }
        $detectedModel = Test-BackendOnline $BackendUrl
        if ($detectedModel) { break }
        Start-Sleep -Seconds 1
    }
    if (-not $detectedModel) {
        if ($startedBackendProc -and -not $startedBackendProc.HasExited) {
            & taskkill /T /F /PID $startedBackendProc.Id *> $null
        } elseif ($startedBackendKind -eq "sync-strata" -and $startedSyncLauncher) {
            & $startedSyncLauncher down *> $null
        }
        throw "$backendLabel did not become ready at $BackendUrl within 180s."
    }
    Write-Host "[pi-sandbox] $backendLabel ready (managed: will stop on exit)." -ForegroundColor Green
}

# Resolve loaded model ID automatically when -Model auto
if ($Model -eq "auto") {
    if ($detectedModel -and $detectedModel -ne "__ok__") {
        $Model = $detectedModel
    } else {
        $Model = if ($Backend -eq "llama-server") { "local" } else { "qwen3.8-flash-next-sync-s" }
    }
}

# Use the same ports as the resident proxy, including non-default MCP deployments.
$apiPort = if ($env:PI_API_PROXY_PORT) { [int]$env:PI_API_PROXY_PORT } else { 18080 }
$egressPort = if ($env:PI_EGRESS_PROXY_PORT) { [int]$env:PI_EGRESS_PROXY_PORT } else { 18888 }

# Generate per-session token (or reuse preset PI_PROXY_TOKEN)
$token = if ($env:PI_PROXY_TOKEN) { $env:PI_PROXY_TOKEN } else { [Convert]::ToBase64String((1..24 | ForEach-Object { Get-Random -Maximum 256 })) }

# Optional AWS Official Emulator sidecar container
$awsEmuContainerName = $null
if ($WithAwsEmulator) {
    $emuExists = ((& wslc image ls 2>$null) | Out-String) -match "(?m)^aws-emulator\s+latest\b"
    if ($UpdateAwsEmulator -or -not $emuExists) {
        Write-Host "[pi-sandbox] Building/updating aws-emulator:latest from upstream LTS..." -ForegroundColor Cyan
        & wslc build --no-cache -f (Join-Path $SandboxDir "Dockerfile.aws-emulator") -t aws-emulator:latest $SandboxDir
    }
    $emuDir = Join-Path $SandboxDir ".aws-emulator"
    New-Item -ItemType Directory -Force -Path $emuDir | Out-Null
    $awsEmuContainerName = "pi-aws-emu-$PID"
    Write-Host "[pi-sandbox] Starting aws-emulator..." -ForegroundColor Cyan
    & wslc run -d --rm --name $awsEmuContainerName -m 512M `
        -p "127.0.0.1:9297:9297" `
        -v "${emuDir}:/home/emulator/.aws/emulator:rw" `
        aws-emulator:latest -b 0.0.0.0 -p 9297 -t off -a off | Out-Null

    $caPem = Join-Path $emuDir "9297\ca.pem"
    $ready = $false
    for ($i = 0; $i -lt 30; $i++) {
        if (Test-Path $caPem) {
            try {
                $tcp = [System.Net.Sockets.TcpClient]::new()
                $tcp.Connect("127.0.0.1", 9297)
                $tcp.Close()
                $ready = $true
                break
            } catch {}
        }
        Start-Sleep -Milliseconds 300
    }
    if (-not $ready) {
        & wslc container stop $awsEmuContainerName 2>$null | Out-Null
        throw "aws-emulator failed to become healthy."
    }
    $env:PI_AWS_EMU_PORT = "19297"
    $env:PI_AWS_EMU_CA = $caPem
    $env:PI_AWS_EMU_CONTAINER = $awsEmuContainerName
    Write-Host "[pi-sandbox] aws-emulator ready via http://${wslIp}:19297" -ForegroundColor Green
}

# Start the host-side proxy or reuse a resident proxy on the configured port.
$proxyProc = $null
$reuseResident = $false
if (-not $WithAwsEmulator) {
    try {
        $probe = [System.Net.Sockets.TcpClient]::new()
        $ar = $probe.BeginConnect("127.0.0.1", $apiPort, $null, $null)
        if ($ar.AsyncWaitHandle.WaitOne(300, $false) -and $probe.Connected) {
            $reuseResident = $true
        }
        $probe.Close()
    } catch {}
}

if ($reuseResident) {
    Write-Host "[pi-sandbox] Reusing resident host proxy on port $apiPort" -ForegroundColor Cyan
    try {
        $hdrs = @{ "Content-Type" = "application/json" }
        if ($token) { $hdrs["Authorization"] = "Bearer $token" }
        $patchObj = @{ workspace = $Workspace }
        if ($explicitBackend) {
            $patchObj["backend"] = $Backend
            try {
                $bu = [uri]$BackendUrl
                if ($Backend -eq "llama-server") {
                    $patchObj["llamaHost"] = $bu.Host
                    $patchObj["llamaPort"] = $bu.Port
                } else {
                    $patchObj["strataHost"] = $bu.Host
                    $patchObj["strataPort"] = $bu.Port
                }
            } catch {}
        }
        $body = $patchObj | ConvertTo-Json -Compress
        Invoke-RestMethod -Method Patch -Uri "http://127.0.0.1:$apiPort/admin/config" -Headers $hdrs -Body $body -TimeoutSec 2 | Out-Null
    } catch {}
} else {
    $env:PI_PROXY_TOKEN = $token
    $env:PI_LOG_DIR = $LogsDir
    $env:PI_WORKSPACE = $Workspace
    $env:PI_ALLOWLIST = Join-Path $SandboxDir "allowlist.json"
    $env:PI_BACKEND = $Backend
    try {
        $bu = [uri]$BackendUrl
        if ($Backend -eq "llama-server") {
            $env:LLAMA_SERVER_HOST = $bu.Host
            $env:LLAMA_SERVER_PORT = [string]$bu.Port
        } else {
            $env:STRATA_HOST = $bu.Host
            $env:STRATA_PORT = [string]$bu.Port
        }
    } catch {}
    $proxyProc = Start-Process -FilePath $proxyExe -PassThru -NoNewWindow

    Start-Sleep -Milliseconds 600
    if ($proxyProc.HasExited) {
        throw "Host proxy failed to start."
    }
}

Write-Host "[pi-sandbox] Host IP: $wslIp | Backend: $backendLabel ($BackendUrl) | Model: $Model | Logs: $LogsDir" -ForegroundColor Cyan
if (-not ($Prompt -or $PromptFile -or $NonInteractive)) {
    Write-Host "[pi-sandbox] Control UI: http://127.0.0.1:$apiPort/admin/ui/?token=$([uri]::EscapeDataString($token))" -ForegroundColor Green
}
Write-Host "[pi-sandbox] Workspace: $Workspace -> /workspace (rw)" -ForegroundColor Cyan
Write-Host "[pi-sandbox] Refs:      $RefsDir -> /refs (ro)" -ForegroundColor Cyan

$temporaryModels = $null
$jobEmuName = $null
$jobEmuState = $null
$jobEmuRoot = $null
try {
    Stop-IfCancelled
    if (-not $RuntimeModelsPath) {
        $temporaryModels = New-TemporaryFile
        $RuntimeModelsPath = $temporaryModels.FullName
    }
    $modelsObj = Get-Content (Join-Path $SandboxDir "models.json") -Raw -Encoding UTF8 | ConvertFrom-Json
    $providerObj = $modelsObj.providers.'sync-strata'
    $providerObj.baseUrl = "http://${wslIp}:$apiPort/v1"
    $providerObj.models[0].id = $Model
    $providerObj.models[0].name = "$backendLabel ($Model)"
    $modelsObj | ConvertTo-Json -Depth 10 | Set-Content -LiteralPath $RuntimeModelsPath -Encoding UTF8

    if ($PromptFile) {
        if (-not (Test-Path $PromptFile)) {
            throw "PromptFile not found: $PromptFile"
        }
        $Prompt = Get-Content -Path $PromptFile -Raw -Encoding UTF8
    }

    $jobEmuArgs = @()
    if ($JobProfile -eq "aws-emulator") {
        Stop-IfCancelled
        $portProbe = [System.Net.Sockets.TcpListener]::new([System.Net.IPAddress]::Loopback, 0)
        $portProbe.Start()
        try { $jobEmuPort = $portProbe.LocalEndpoint.Port }
        finally { $portProbe.Stop() }

        $jobEmuRoot = (Resolve-Path -LiteralPath (Split-Path -Parent $RuntimeModelsPath)).Path
        $statePath = Join-Path $jobEmuRoot "$ContainerName.aws-emulator"
        $jobEmuState = (New-Item -ItemType Directory -Path $statePath).FullName
        $statePortDir = (New-Item -ItemType Directory -Path (Join-Path $jobEmuState "$jobEmuPort")).FullName
        $containerState = "/home/emulator/.aws/emulator/$jobEmuPort"
        $endpoint = "https://127.0.0.1:$jobEmuPort"
        $caPem = Join-Path $statePortDir "ca.pem"
        $name = "$ContainerName-aws"
        Write-Host "[pi-sandbox] Starting AWS Emulator: $name ($endpoint, telemetry off)"
        $jobEmuName = $name
        & wslc run -d --rm --cap-drop=ALL --name $jobEmuName -m 512M `
            -p "127.0.0.1:${jobEmuPort}:$jobEmuPort" `
            aws-emulator:latest -b 0.0.0.0 -p $jobEmuPort -a on -t off | Out-Null
        if ($LASTEXITCODE -ne 0) { throw "Unable to start the job AWS Emulator (wslc exit $LASTEXITCODE)." }

        $ready = $false
        $deadline = [DateTime]::UtcNow.AddSeconds(45)
        while ([DateTime]::UtcNow -lt $deadline) {
            Stop-IfCancelled
            if (-not (Test-Path -LiteralPath $caPem)) {
                # Keep the emulator's writable state on Linux, where it can set file permissions.
                & wslc cp "${jobEmuName}:$containerState/ca.pem" $statePortDir *> $null
            }
            if (Test-Path -LiteralPath $caPem) {
                & curl.exe --silent --fail --noproxy "*" --max-time 2 --cacert $caPem "$endpoint/__admin/health" *> $null
                if ($LASTEXITCODE -eq 0) {
                    $ready = $true
                    break
                }
            }
            Start-Sleep -Milliseconds 400
        }
        if (-not $ready) { throw "The job AWS Emulator did not pass its TLS health check." }
        foreach ($file in "config", "emulator_credentials") {
            & wslc cp "${jobEmuName}:$containerState/$file" $statePortDir *> $null
            if ($LASTEXITCODE -ne 0) { throw "Could not copy the AWS Emulator $file file into the job." }
        }
        Write-Host "[pi-sandbox] AWS Emulator ready: $jobEmuName ($endpoint)"
        $jobEmuArgs = @(
            "--network", "container:$jobEmuName",
            "-v", "${statePortDir}:${containerState}:ro",
            "-e", "AWS_ENDPOINT_URL=$endpoint",
            "-e", "AWS_CONFIG_FILE=$containerState/config",
            "-e", "AWS_SHARED_CREDENTIALS_FILE=$containerState/emulator_credentials",
            "-e", "AWS_CA_BUNDLE=$containerState/ca.pem",
            "-e", "AWS_REGION=us-east-1",
            "-e", "AWS_DEFAULT_REGION=us-east-1",
            "-e", "AWS_EC2_METADATA_DISABLED=true",
            "-e", "AWS_PAGER="
        )
    }

    $isBatch = [bool]$Prompt -or $NonInteractive
    $proxyUrl = "http://${wslIp}:$egressPort"
    $wslcArgs = @("run", "--rm")
    if ($ContainerName) {
        $wslcArgs += @("--name", $ContainerName)
    }
    if (-not $isBatch) {
        $wslcArgs += "-it"
    }
    $wslcArgs += @(
        "--cap-drop=ALL",
        "-u", "agent",
        "-w", "/workspace",
        "-e", "STRATA_PROXY_TOKEN=$token",
        "-e", "PI_PROXY_URL=http://${wslIp}:$apiPort",
        "-e", "HTTP_PROXY=$proxyUrl",
        "-e", "HTTPS_PROXY=$proxyUrl",
        "-e", "http_proxy=$proxyUrl",
        "-e", "https_proxy=$proxyUrl",
        "-e", "NO_PROXY=localhost,127.0.0.1,$wslIp",
        "-e", "no_proxy=localhost,127.0.0.1,$wslIp",
        "-v", "${Workspace}:/workspace:rw",
        "-v", "${RefsDir}:/refs:ro",
        "-v", "${SessionsDir}:/home/agent/.pi/agent/sessions:rw",
        "-v", "${RuntimeModelsPath}:/home/agent/.pi/agent/models.json:ro",
        "-v", "$(Join-Path $PiConfigDir 'APPEND_SYSTEM.md'):/home/agent/.pi/agent/APPEND_SYSTEM.md:ro",
        "-v", "$(Join-Path $PiConfigDir 'extensions'):/home/agent/.pi/agent/extensions:ro",
        "-v", "$(Join-Path $PiConfigDir 'skills'):/home/agent/.pi/agent/skills:ro",
        "-v", "$(Join-Path $PiConfigDir 'agents'):/home/agent/.pi/agent/agents:ro",
        "-v", "$(Join-Path $PiConfigDir 'prompts'):/home/agent/.pi/agent/prompts:ro",
        "-v", "$(Join-Path $SandboxDir 'shims\idf.py'):/usr/local/bin/idf.py:ro"
    )
    if ($JobProfile -eq "aws-emulator") {
        $wslcArgs += $jobEmuArgs
    } else {
        $wslcArgs += @("-p", "127.0.0.1:3000:3000", "-p", "127.0.0.1:5173:5173", "-p", "127.0.0.1:8000:8000")
    }

    if ($ShmSize) {
        $wslcArgs += @("--shm-size", $ShmSize)
    }

    if ($GitHubToken) {
        $wslcArgs += @("-e", "GITHUB_TOKEN=$GitHubToken", "-e", "GH_TOKEN=$GitHubToken")
    }

    if ($WithAwsEmulator) {
        $emuEndpoint = "http://${wslIp}:19297"
        $wslcArgs += @(
            "-e", "AWS_ENDPOINT_URL=$emuEndpoint",
            "-e", "AWS_ACCESS_KEY_ID=test",
            "-e", "AWS_SECRET_ACCESS_KEY=test",
            "-e", "AWS_DEFAULT_REGION=us-east-1"
        )
    }

    $dreamRunId = "run-$(Get-Date -Format 'yyyyMMdd-HHmmss')-$([guid]::NewGuid().ToString('N').Substring(0,6))"
    $wslcArgs += @("-e", "PI_DREAM_RUN_ID=$dreamRunId")
    if ($EnableDream) {
        $wslcArgs += @("-e", "PI_DREAM=1")
        Write-Host "[pi-sandbox] Dream Harness: ON (runId=$dreamRunId, hybrid vec+rand)" -ForegroundColor Magenta
    }

    $baseArgs = @($wslcArgs)
    $runArgs = @($baseArgs) + @($Image, "--provider", "sync-strata", "--model", $Model)
    if ($Prompt) {
        $runArgs += @("-p", $Prompt)
    }
    if ($PiArgs) {
        $runArgs += $PiArgs
    }

    Stop-IfCancelled
    & wslc @runArgs
    Stop-IfCancelled
    if ($LASTEXITCODE -ne 0) {
        throw "pi-sandbox exited with code $LASTEXITCODE"
    }

    if ($isBatch -and (Test-Path -LiteralPath (Join-Path $Workspace ".pi\verifier.json"))) {
        $doneFile = Join-Path $Workspace ".pi\DONE.json"
        for ($retry = 1; $retry -le 2; $retry++) {
            if (-not (Test-Path $doneFile)) { break }
            try {
                $doneObj = Get-Content $doneFile -Raw | ConvertFrom-Json
                if ($doneObj.targetMet -eq $true) { break }
            } catch { break }
            Write-Host "[pi-sandbox] Target not met yet; auto-continuing (round $retry/2)..." -ForegroundColor Yellow
            $contArgs = @($baseArgs) + @(
                $Image, "--provider", "sync-strata", "--model", $Model,
                "--continue", "-p",
                "Target score is not met yet. Continue using tools, finish all remaining deliverables (tests, E2E, README, git commit), and run verify_metrics until TARGET MET."
            )
            Stop-IfCancelled
            & wslc @contArgs
            Stop-IfCancelled
            if ($LASTEXITCODE -ne 0) {
                throw "pi-sandbox continuation exited with code $LASTEXITCODE"
            }
        }
    }

    # Automatic post-task Dream consolidation only when .pi/memory/dream.md grows past 12 KB
    $dreamMemPath = Join-Path $Workspace ".pi\memory\dream.md"
    if ($EnableDream -and (Test-Path $dreamMemPath) -and ((Get-Item $dreamMemPath).Length -gt 12288)) {
        Write-Host "[pi-sandbox] Dream memory > 12 KB; running auto-consolidation pass..." -ForegroundColor Magenta
        $consArgs = @($baseArgs) + @(
            "-e", "PI_DREAM=0",
            $Image, "--provider", "sync-strata", "--model", $Model,
            "--continue", "-p",
            "[DREAM CONSOLIDATION] Review .pi/memory/dream.md: merge duplicate notes, promote durable cross-task lessons to [Principle], keep concrete [Dead End] warnings, and prune redundant [Note] lines so the file stays concise (< 6 KB). Do not modify source code."
        )
        Stop-IfCancelled
        & wslc @consArgs
        Stop-IfCancelled
    }

    # Post-task Dream evaluation report
    $evalScript = Join-Path $SandboxDir "eval-dream.mjs"
    $hasDreamCfg = Test-Path (Join-Path $Workspace ".pi\dream.json")
    if ((Test-Path $evalScript) -and ($EnableDream -or $hasDreamCfg)) {
        & node $evalScript --run $dreamRunId --workspace $Workspace
    }
}
finally {
    if ($jobEmuName) { Stop-JobEmulator $jobEmuName }
    if ($jobEmuState) {
        $dir = Get-Item -LiteralPath $jobEmuState
        if ($dir.FullName -eq (Join-Path $jobEmuRoot "$ContainerName.aws-emulator") -and
            -not ($dir.Attributes -band [IO.FileAttributes]::ReparsePoint)) {
            Remove-Item -LiteralPath $dir.FullName -Recurse -Force
        } else {
            throw "Could not safely remove the job AWS Emulator state directory."
        }
    }
    if ($temporaryModels) {
        Remove-Item -LiteralPath $temporaryModels.FullName -ErrorAction SilentlyContinue
    }
    if ($proxyProc -and -not $proxyProc.HasExited) {
        Stop-Process -Id $proxyProc.Id -Force -ErrorAction SilentlyContinue
        Write-Host "[pi-sandbox] Host proxy stopped." -ForegroundColor Yellow
    }
    if ($awsEmuContainerName) {
        & wslc container stop $awsEmuContainerName 2>$null | Out-Null
        Write-Host "[pi-sandbox] aws-emulator ($awsEmuContainerName) stopped." -ForegroundColor Yellow
    }
    if ($startedBackendKind -eq "llama-server" -and $startedBackendProc) {
        if (-not $startedBackendProc.HasExited) {
            & taskkill /T /F /PID $startedBackendProc.Id *> $null
        }
        Write-Host "[pi-sandbox] Managed llama-server stopped." -ForegroundColor Yellow
    } elseif ($startedBackendKind -eq "sync-strata" -and $startedSyncLauncher) {
        & $startedSyncLauncher down *> $null
        Write-Host "[pi-sandbox] Managed Sync-Strata stopped." -ForegroundColor Yellow
    }
}
