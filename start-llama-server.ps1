param(
    [Parameter(Mandatory = $false)]
    [string]$ModelPath = "",

    [Parameter(Mandatory = $false)]
    [string]$ModelsDir = "",

    [Parameter(Mandatory = $false)]
    [string]$HostAddr = "127.0.0.1",

    [Parameter(Mandatory = $false)]
    [int]$Port = 8081,

    [Parameter(Mandatory = $false)]
    [int]$CtxSize = 65536,

    [Parameter(Mandatory = $false)]
    [int]$GpuLayers = 99,

    [Parameter(Mandatory = $false)]
    [ValidateSet("f16", "q8_0", "q4_0")]
    [string]$KvCacheType = "q8_0",

    [Parameter(Mandatory = $false)]
    [string]$DraftModelPath = "",

    [Parameter(Mandatory = $false)]
    [int]$DraftMax = 15,

    [Parameter(Mandatory = $false)]
    [switch]$NoDFlash,

    [Parameter(Mandatory = $false)]
    [string]$MmprojPath = "",

    [Parameter(Mandatory = $false)]
    [switch]$NoMmproj,

    [Parameter(Mandatory = $false)]
    [string]$LlamaServerExe = "",

    [Parameter(ValueFromRemainingArguments = $true)]
    [string[]]$ExtraArgs
)

$ErrorActionPreference = "Stop"

# Load optional gitignored .env.local values without overriding explicit environment variables
$envLocal = Join-Path $PSScriptRoot ".env.local"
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

if (-not $ModelsDir) {
    $ModelsDir = if ($env:PI_LLAMA_MODELS_DIR) { $env:PI_LLAMA_MODELS_DIR } else { Join-Path $PSScriptRoot "models" }
}
if (-not $ModelPath -and $env:PI_LLAMA_MODEL) {
    $ModelPath = $env:PI_LLAMA_MODEL
}
if (-not $DraftModelPath -and $env:PI_LLAMA_DRAFT_MODEL) {
    $DraftModelPath = $env:PI_LLAMA_DRAFT_MODEL
}
if (-not $MmprojPath -and $env:PI_LLAMA_MMPROJ) {
    $MmprojPath = $env:PI_LLAMA_MMPROJ
}
if (-not $LlamaServerExe -and $env:PI_LLAMA_EXE) {
    $LlamaServerExe = $env:PI_LLAMA_EXE
}

# Locate llama-server executable (explicit -> PATH -> sibling llama.cpp -> WinGet)
if (-not $LlamaServerExe) {
    $cmd = Get-Command llama-server -ErrorAction SilentlyContinue
    if ($cmd) {
        $LlamaServerExe = $cmd.Source
    } else {
        $parentDir = Split-Path -Parent $PSScriptRoot
        $candidates = @(
            (Join-Path $parentDir "llama.cpp\llama-server.exe"),
            (Join-Path $parentDir "llama-server\llama-server.exe"),
            (Join-Path $env:LOCALAPPDATA "Microsoft\WinGet\Links\llama-server.exe")
        )
        foreach ($c in $candidates) {
            if (Test-Path -LiteralPath $c) {
                $LlamaServerExe = $c
                break
            }
        }
    }
}
if (-not $LlamaServerExe) {
    Write-Host "[llama-server] llama-server.exe was not found." -ForegroundColor Red
    Write-Host "Install it via winget or download a CUDA build from https://github.com/ggml-org/llama.cpp/releases" -ForegroundColor Yellow
    Write-Host "Or set PI_LLAMA_EXE in environment / .env.local." -ForegroundColor Cyan
    exit 1
}

# Locate main GGUF model (skip dflash* and mmproj* auxiliary files)
if (-not $ModelPath -and (Test-Path -LiteralPath $ModelsDir)) {
    $found = Get-ChildItem -Path $ModelsDir -Recurse -Filter "*.gguf" -ErrorAction SilentlyContinue |
        Where-Object { $_.Name -notmatch "^(dflash|mmproj)" } |
        Sort-Object Name |
        Select-Object -First 1
    if ($found) {
        $ModelPath = $found.FullName
    }
}
if (-not $ModelPath -or -not (Test-Path -LiteralPath $ModelPath)) {
    Write-Host "[llama-server] GGUF model not found." -ForegroundColor Red
    Write-Host "Set PI_LLAMA_MODEL or PI_LLAMA_MODELS_DIR (in environment or .env.local), or pass -ModelPath <file.gguf>." -ForegroundColor Yellow
    exit 1
}

# Auto-detect optional DFlash speculative decoding draft model
if (-not $NoDFlash -and -not $DraftModelPath) {
    foreach ($dir in @((Split-Path -Parent $ModelPath), $ModelsDir)) {
        if (-not $dir -or -not (Test-Path -LiteralPath $dir)) { continue }
        $draftFound = Get-ChildItem -Path $dir -Recurse -Filter "dflash*.gguf" -ErrorAction SilentlyContinue |
            Sort-Object Name |
            Select-Object -First 1
        if ($draftFound) {
            $DraftModelPath = $draftFound.FullName
            break
        }
    }
}

# Auto-detect optional mmproj vision projector
if (-not $NoMmproj -and -not $MmprojPath) {
    foreach ($dir in @((Split-Path -Parent $ModelPath), $ModelsDir)) {
        if (-not $dir -or -not (Test-Path -LiteralPath $dir)) { continue }
        $mmFound = Get-ChildItem -Path $dir -Recurse -Filter "mmproj*.gguf" -ErrorAction SilentlyContinue |
            Sort-Object Name |
            Select-Object -First 1
        if ($mmFound) {
            $MmprojPath = $mmFound.FullName
            break
        }
    }
}

$argsList = @(
    "-m", $ModelPath,
    "--host", $HostAddr,
    "--port", "$Port",
    "-ngl", "$GpuLayers",
    "-fa", "on",
    "-c", "$CtxSize",
    "--cache-type-k", $KvCacheType,
    "--cache-type-v", $KvCacheType,
    "--jinja",
    "-np", "1",
    "-b", "2048",
    "-ub", "512"
)
if (-not $NoMmproj -and $MmprojPath -and (Test-Path -LiteralPath $MmprojPath)) {
    $argsList += @("--mmproj", $MmprojPath)
}
if (-not $NoDFlash -and $DraftModelPath -and (Test-Path -LiteralPath $DraftModelPath)) {
    $argsList += @(
        "-md", $DraftModelPath,
        "--spec-type", "draft-dflash",
        "--spec-draft-n-max", "$DraftMax"
    )
}
if ($ExtraArgs) {
    $argsList += $ExtraArgs
}

Write-Host "[llama-server] Exe:   $LlamaServerExe" -ForegroundColor Cyan
Write-Host "[llama-server] Model: $ModelPath" -ForegroundColor Cyan
if (-not $NoMmproj -and $MmprojPath -and (Test-Path -LiteralPath $MmprojPath)) {
    Write-Host "[llama-server] Vision: $MmprojPath" -ForegroundColor Cyan
}
if (-not $NoDFlash -and $DraftModelPath -and (Test-Path -LiteralPath $DraftModelPath)) {
    Write-Host "[llama-server] Draft: $DraftModelPath (draft-dflash, max=$DraftMax)" -ForegroundColor Magenta
}
Write-Host "[llama-server] URL:   http://${HostAddr}:$Port (ctx=$CtxSize, kv=$KvCacheType, ngl=$GpuLayers)" -ForegroundColor Green
Write-Host "[llama-server] Tip:   Run pi-sandbox with: .\run-pi.ps1 -Workspace <path>" -ForegroundColor Yellow

& $LlamaServerExe @argsList
