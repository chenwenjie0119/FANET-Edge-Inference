#!/usr/bin/env bash
#
# stage0 一条命令构建 + 自检（WSL / Linux / 树莓派）
#   bash scripts/stage0-check.sh
#
# 做五件事：
#   1. 用 gcc 编译 stage0 udp_gateway 与 stage1 gateway（-Wall -Wextra -Werror）并做 --help 冒烟
#   2. Python 语法检查 + worker.py 单元测试（不依赖 pymavlink）
#   3. 端点拓扑自检：worker 默认端点必须是 udpin:，否则网关 sendto 出去的遥测无人接收
#   4. 回归护栏：网关不得残留 recvfrom(..., NULL, NULL)；netem 脚本不得叠加 iptables 丢包
#   5. 若本机有 go，运行 go vet 与 go test
#
# 退出码：全部通过 0，任一失败非 0。
#
# 双模式：
#   - 在 Linux 内核上（WSL 内部 / GitHub Actions ubuntu-latest / 树莓派）直接使用本机工具链。
#   - 仅在 Windows 原生 shell（Git Bash / MSYS2）下，才委派给 WSL 以获得 Linux gcc。
# IN_WSL=1 为显式逃生阀，用于手工禁止委派 WSL。

set -u

ABS_ROOT="$(cd "$(dirname "$0")/.." && pwd)"

if [ -z "${IN_WSL:-}" ] && [ "$(uname -s 2>/dev/null)" != "Linux" ]; then
    # Windows 风格路径转 WSL 挂载路径：/c/Users/... 或 C:/Users/... -> /mnt/c/Users/...
    _wsl_root="$ABS_ROOT"
    case "$_wsl_root" in
        /mnt/*) : ;;
        /[A-Za-z]/*)
            _drv=$(printf '%s' "${_wsl_root#/}" | cut -c1 | tr '[:upper:]' '[:lower:]')
            _wsl_root="/mnt/$_drv/${_wsl_root#/?/}"
            ;;
        [A-Za-z]:/*)
            _drv=$(printf '%s' "${_wsl_root%%:*}" | tr '[:upper:]' '[:lower:]')
            _wsl_root="/mnt/$_drv${_wsl_root#?:}"
            ;;
        *) _wsl_root="" ;;
    esac
    if [ -n "$_wsl_root" ]; then
        for _cmd in wsl.exe wsl; do
            if command -v "$_cmd" >/dev/null 2>&1; then
                IN_WSL=1 exec "$_cmd" -e bash "$_wsl_root/scripts/stage0-check.sh"
            fi
        done
    fi
fi

cd "$ABS_ROOT" || exit 1
ROOT=$(pwd)
BUILD="$ROOT/build"
PY=${PYTHON:-python3}
if ! command -v "$PY" >/dev/null 2>&1 && command -v python >/dev/null 2>&1; then
    PY=python
fi
FAIL=0

pass() { echo "[PASS] $1"; }
fail() { echo "[FAIL] $1"; FAIL=$((FAIL + 1)); }
info() { echo "[ -- ] $1"; }

echo "== 0. 环境 =="
if command -v gcc >/dev/null 2>&1; then
    pass "gcc: $(gcc --version | head -n1)"
else
    fail "未找到 gcc（WSL 里执行: sudo apt install -y build-essential）"
fi
echo "   工作目录: $ROOT"

echo "== 1. C 网关编译与冒烟测试 =="
mkdir -p "$BUILD/stage0" "$BUILD/stage1"
if command -v gcc >/dev/null 2>&1; then
    if gcc -O2 -Wall -Wextra -o "$BUILD/stage0/udp_gateway" stage0/c/udp_gateway.c 2>"$BUILD/stage0/cc.log"; then
        pass "udp_gateway 编译通过"
        [ -s "$BUILD/stage0/cc.log" ] && { info "编译告警："; sed 's/^/       /' "$BUILD/stage0/cc.log"; }
        if "$BUILD/stage0/udp_gateway" --help >/dev/null 2>&1; then
            pass "udp_gateway --help 冒烟通过"
        else
            fail "udp_gateway --help 返回非 0"
        fi
    else
        fail "udp_gateway 编译失败："
        sed 's/^/       /' "$BUILD/stage0/cc.log"
    fi

    if gcc -O2 -Wall -Wextra -Werror -o "$BUILD/stage1/gateway" stage1/c/gateway.c 2>"$BUILD/stage1/cc.log"; then
        pass "stage1 gateway 编译零告警通过 (-Wall -Wextra -Werror)"
        if "$BUILD/stage1/gateway" --help >/dev/null 2>&1; then
            pass "gateway --help 冒烟通过"
        else
            fail "gateway --help 返回非 0"
        fi
        if "$BUILD/stage1/gateway" >/dev/null 2>&1; then
            fail "gateway 无参数应返回非 0"
        else
            pass "gateway 缺参数正确拒绝运行"
        fi
    else
        fail "stage1 gateway 编译失败（含告警即失败）："
        sed 's/^/       /' "$BUILD/stage1/cc.log"
    fi
fi

echo "== 2. Python 语法检查与单元测试 =="
if command -v "$PY" >/dev/null 2>&1; then
    if "$PY" -m py_compile stage0/python/worker.py examples/telemetry/telemetry.py >/dev/null 2>&1; then
        pass "worker.py / telemetry.py 语法通过（$("$PY" -V 2>&1)）"
    else
        fail "Python 语法检查失败"
    fi
    if (cd stage0/python && "$PY" -m unittest test_worker.py >/dev/null 2>&1); then
        pass "worker.py 单元测试通过（RTL/非阻塞上报/电量边界）"
    else
        fail "worker.py 单元测试失败，请执行 cd stage0/python && $PY -m unittest -v test_worker.py 查看"
    fi
else
    info "未找到 $PY，跳过 Python 检查"
fi

echo "== 3. 端点拓扑自检（P0-1 回归护栏）=="
if grep -q 'default="udpin:0.0.0.0:14550"' stage0/python/worker.py; then
    pass "worker 默认端点 = udpin:0.0.0.0:14550，网关 sendto 的遥测能被接收"
else
    fail "worker 默认端点不是 udpin:0.0.0.0:14550，遥测可能无人接收"
fi
if grep -q 'DST_PORT 14550' stage0/c/udp_gateway.c; then
    pass "网关默认转发目标端口 14550 与 worker 监听端口一致"
else
    fail "网关默认端口与 worker 不一致"
fi

echo "== 4. 安全与丢包回归护栏（P0-2 / P0-3）=="
if grep -rn 'recvfrom(.*NULL, NULL)' stage0/c stage1/c >/dev/null 2>&1; then
    fail "仍有 recvfrom(..., NULL, NULL)：指令入口未校验来源"
else
    pass "C 网关均取回源地址，无 NULL, NULL 调用"
fi
if grep -q 'iptables -A INPUT' stage1/netem/asymmetric-test.sh; then
    fail "asymmetric-test.sh 仍有 iptables 随机丢包，会与 netem 叠加"
else
    pass "下行丢包只在 ifb0 netem 施加一处，无双丢包叠加"
fi

echo "== 5. Go vet 与单元测试 =="
if command -v go >/dev/null 2>&1; then
    ok=1
    for d in stage0/go stage1/go examples/heartbeat; do
        (cd "$d" && go vet ./... && go test ./...) || ok=0
    done
    if [ "$ok" -eq 1 ]; then
        pass "Go 三个模块 go vet + go test 全部通过"
    else
        fail "Go vet/test 存在失败项"
    fi
else
    info "未找到 go，跳过 Go 测试"
fi

echo
if [ "$FAIL" -eq 0 ]; then
    echo "== 自检全部通过 =="
    exit 0
fi
echo "== 自检失败 $FAIL 项 =="
exit 1
