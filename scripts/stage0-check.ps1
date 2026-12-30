# stage0 一条命令构建 + 自检（Windows 侧入口）
#
#   powershell -ExecutionPolicy Bypass -File scripts\stage0-check.ps1
#
# 为什么需要这个脚本：
#   Windows 默认没有 gcc，C 目标只能交给 WSL 里的 gcc 编译；
#   而 WSL 里没有 go，Go 目标只能用 Windows 侧的 go 编译。
#   本脚本把两边拼起来，用一条命令给出完整的 stage0 构建结论。
#
# 退出码：全部通过 0，任一失败 1。

$ErrorActionPreference = 'Continue'
try { [Console]::OutputEncoding = [System.Text.Encoding]::UTF8 } catch { }

$Root = Split-Path -Parent $PSScriptRoot
$Fail = 0

function Pass($msg) { Write-Host "[PASS] $msg" }
function Fail($msg) { Write-Host "[FAIL] $msg"; $script:Fail = $script:Fail + 1 }
function Info($msg) { Write-Host "[ -- ] $msg" }

Write-Host "== 0. 环境 =="
Write-Host "   仓库: $Root"

# C:\a\b -> /mnt/c/a/b（避免依赖 wslpath 的参数编码）
$drive = $Root.Substring(0, 1).ToLower()
$rest = $Root.Substring(2) -replace '\\', '/'
$WslRoot = "/mnt/$drive$rest"

$wsl = Get-Command wsl.exe -ErrorAction SilentlyContinue
$go = Get-Command go -ErrorAction SilentlyContinue

# go 装在非默认目录时（比如 go-sdk 解压版）补一次 PATH 探测
if (-not $go) {
    $cand = Join-Path $env:USERPROFILE 'go-sdk\go\bin'
    if (Test-Path (Join-Path $cand 'go.exe')) {
        $env:PATH = "$env:PATH;$cand"
        $go = Get-Command go -ErrorAction SilentlyContinue
    }
}

if ($wsl) { Pass "已找到 WSL" } else { Fail "未找到 wsl.exe，C 目标无法编译" }
if ($go) { Pass "已找到 go: $((& go version) -join ' ')" } else { Fail "未找到 go，Go 目标无法编译" }

Write-Host "== 1. C 目标（WSL gcc）=="
if ($wsl) {
    & wsl.exe -e bash -lc "cd '$WslRoot' && bash scripts/stage0-check.sh"
    if ($LASTEXITCODE -ne 0) { Fail "WSL 侧 stage0 自检未通过（退出码 $LASTEXITCODE）" }
    else { Pass "WSL 侧 stage0 构建与自检通过" }
}

Write-Host "== 2. Go 目标与单元测试（Windows go）=="
if ($go) {
    foreach ($item in @(
        @{ Dir = 'stage0\go';          Out = 'build\stage0\master.exe' },
        @{ Dir = 'stage1\go';          Out = 'build\stage1\master.exe' },
        @{ Dir = 'examples\heartbeat'; Out = 'build\heartbeat.exe' }
    )) {
        $outDir = Split-Path -Parent (Join-Path $Root $item.Out)
        if (-not (Test-Path $outDir)) { New-Item -ItemType Directory -Path $outDir -Force | Out-Null }
        $out = Join-Path $Root $item.Out
        Push-Location (Join-Path $Root $item.Dir)
        & go build -o $out .
        $code = $LASTEXITCODE
        & go vet ./...
        if ($LASTEXITCODE -ne 0) { $code = $LASTEXITCODE }
        & go test ./...
        if ($LASTEXITCODE -ne 0) { $code = $LASTEXITCODE }
        Pop-Location
        if ($code -eq 0) { Pass "$($item.Dir) 构建 + go vet + go test 通过 -> $out" }
        else { Fail "$($item.Dir) 构建或测试失败（退出码 $code）" }
    }
} else {
    Info "跳过 Go 构建与测试"
}

Write-Host "== 3. Python 语法与单元测试（Windows python）=="
$py = Get-Command python3 -ErrorAction SilentlyContinue
if (-not $py) { $py = Get-Command python -ErrorAction SilentlyContinue }
if ($py) {
    Push-Location $Root
    & $py.Source -m py_compile stage0\python\worker.py examples\telemetry\telemetry.py
    $code = $LASTEXITCODE
    Push-Location (Join-Path $Root 'stage0\python')
    & $py.Source -m unittest test_worker.py
    if ($LASTEXITCODE -ne 0) { $code = $LASTEXITCODE }
    Pop-Location
    Pop-Location
    if ($code -eq 0) { Pass "Python 语法检查 + worker.py 单元测试通过" }
    else { Fail "Python 检查或单元测试失败（退出码 $code）" }
} else {
    Info "未找到 python，跳过 Python 检查"
}

Write-Host ""
if ($Fail -eq 0) {
    Write-Host "== stage0 构建与自检全部通过 =="
    exit 0
}
Write-Host "== 失败 $Fail 项 =="
exit 1
