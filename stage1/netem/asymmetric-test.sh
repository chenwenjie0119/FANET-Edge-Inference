#!/usr/bin/env bash
# asymmetric-test.sh
# 真实弱网环境模拟：上下行不对称（上行 UDP 延迟+可选抖动，下行 UDP 丢包）。
#
# 原理：
#   tc netem 只能作用在 egress（本机发出）。下行流量先经 ingress mirred 重定向到 ifb0，
#   再在 ifb0 上用 prio + netem 施加丢包。
#
# 用法:
#   sudo bash asymmetric-test.sh start [网卡名] [丢包%] [延迟] [抖动]
#   sudo bash asymmetric-test.sh stop  [网卡名]
#
# 参数优先级：环境变量 > 位置参数 > 默认值。
#   默认: IFACE=eth0 LOSS=20 DELAY=200ms JITTER="" PORT=14550
#   例1: sudo LOSS=5 DELAY=100ms bash asymmetric-test.sh start eth0
#   例2: sudo bash asymmetric-test.sh start bat0 30 200ms 5ms
#   （同时兼容环境变量与 docs/06-roadmap.md 第 4 周位置参数调用方式）
#
# 丢包与延迟的作用范围（避免误伤管理通道）：
#   - 上行（egress $IFACE）：仅 UDP 目的端口 $PORT 加 DELAY(+JITTER)，其它流量直通 1:2。
#   - 下行（ifb0）：仅匹配 UDP 目的或源端口 $PORT 的流量进入丢包队列 20:1；
#     SSH(22)、HTTP(8080) 等其它下行流量直通 20:2，不会被丢包（避免远程把自己踢下线）。
#   - 下行丢包只在一处施加（ifb0 netem），不叠加 iptables 随机丢包（两处各 20% 会变成 36%）。
set -Eeuo pipefail

ACTION="${1:-start}"
IFACE="${IFACE:-${2:-eth0}}"
LOSS="${LOSS:-${3:-20}}"
DELAY="${DELAY:-${4:-200ms}}"
JITTER="${JITTER:-${5:-}}"
PORT="${PORT:-14550}"

# 参数合法性校验（在改动任何系统网络配置之前失败退出）
if [[ ! "$LOSS" =~ ^[0-9]+$ ]] || [ "$LOSS" -gt 100 ]; then
    echo "ERROR: LOSS 必须是 0..100 的整数，当前: $LOSS" >&2
    exit 1
fi
if [[ ! "$PORT" =~ ^[0-9]+$ ]] || [ "$PORT" -lt 1 ] || [ "$PORT" -gt 65535 ]; then
    echo "ERROR: PORT 必须是 1..65535 的整数，当前: $PORT" >&2
    exit 1
fi

# 纯数字延迟/抖动自动补 ms 单位（如 DELAY=200 等价 200ms，方便矩阵脚本传参）
if [[ "$DELAY" =~ ^[0-9]+$ ]]; then
    DELAY="${DELAY}ms"
fi
if [ -n "$JITTER" ] && [[ "$JITTER" =~ ^[0-9]+$ ]]; then
    JITTER="${JITTER}ms"
fi

# 忽略失败执行：清理类动作（规则本就不存在时）不应中断脚本
quiet() { "$@" 2>/dev/null || true; }

# 依赖检查（iptables 仅在 stop 时清理旧版本遗留规则，不作硬依赖）
for cmd in sudo tc ip modprobe grep; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
        echo "ERROR: required command not found: $cmd" >&2
        exit 1
    fi
done

NETEM_DELAY_ARGS=("$DELAY")
if [ -n "$JITTER" ]; then
    NETEM_DELAY_ARGS+=("$JITTER")
fi

stop_rules() {
    echo "==> cleanup"
    quiet sudo tc qdisc del dev "$IFACE" parent 1:1
    quiet sudo tc qdisc del dev "$IFACE" root
    quiet sudo tc qdisc del dev "$IFACE" handle ffff: ingress
    quiet sudo tc qdisc del dev ifb0 root
    quiet sudo ip link set ifb0 down
    # 兼容清理：旧版本曾用 iptables 对 udp/14550 再丢 20%
    if command -v iptables >/dev/null 2>&1; then
        quiet sudo iptables -D INPUT -p udp --dport 14550 \
            -m statistic --mode random --probability 0.2 \
            -m comment --comment "fanet-netem" -j DROP
        quiet sudo iptables -D INPUT -m comment --comment "fanet-netem" -j DROP
    fi
    echo "OK: 已清理"
}

start_rules() {
    if ! ip link show "$IFACE" >/dev/null 2>&1; then
        echo "ERROR: network interface not found: $IFACE" >&2
        return 1
    fi

    # 中途任一步失败自动回滚已配置规则，避免留下半配置状态
    trap 'echo "ERROR: start failed mid-way, rolling back rules..." >&2; stop_rules' ERR

    echo "==> [UP]    $IFACE egress: ${DELAY}${JITTER:+ + $JITTER jitter} on udp dport $PORT only"
    quiet sudo tc qdisc del dev "$IFACE" root
    quiet sudo tc qdisc del dev "$IFACE" handle ffff: ingress
    # priomap 值为 band 序号(0,1,2)：1 对应第二个 band 1:2 直通；命中 filter 的走 1:1 netem
    sudo tc qdisc add dev "$IFACE" root handle 1: prio bands 3 priomap 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1
    sudo tc qdisc add dev "$IFACE" parent 1:1 handle 10: netem delay "${NETEM_DELAY_ARGS[@]}"
    sudo tc filter add dev "$IFACE" parent 1: protocol ip prio 1 u32 \
        match ip protocol 17 0xff \
        match udp dst port "$PORT" 0xffff \
        flowid 1:1
    sudo tc filter add dev "$IFACE" parent 1: protocol ip prio 2 u32 match u32 0 0 flowid 1:2

    echo "==> [DOWN]  ifb0 ingress: loss ${LOSS}% on udp port $PORT ONLY (SSH/HTTP passthrough)"
    sudo modprobe ifb numifbs=1
    sudo ip link set ifb0 up
    quiet sudo tc qdisc del dev ifb0 root
    sudo tc qdisc add dev "$IFACE" handle ffff: ingress
    sudo tc filter add dev "$IFACE" parent ffff: protocol ip u32 match u32 0 0 \
        action mirred egress redirect dev ifb0

    # ifb0 上用 prio 分流：priomap 1 指向 20:2 直通，仅匹配端口 $PORT 的 UDP 进 20:1 丢包队列
    sudo tc qdisc add dev ifb0 root handle 20: prio bands 3 priomap 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1 1
    sudo tc qdisc add dev ifb0 parent 20:1 handle 30: netem loss "${LOSS}%"
    sudo tc filter add dev ifb0 parent 20: protocol ip prio 1 u32 \
        match ip protocol 17 0xff match udp dst port "$PORT" 0xffff flowid 20:1
    sudo tc filter add dev ifb0 parent 20: protocol ip prio 1 u32 \
        match ip protocol 17 0xff match udp src port "$PORT" 0xffff flowid 20:1
    sudo tc filter add dev ifb0 parent 20: protocol ip prio 2 u32 match u32 0 0 flowid 20:2

    echo "==> active rules:"
    sudo tc qdisc show dev "$IFACE"
    sudo tc qdisc show dev ifb0

    trap - ERR
}

case "$ACTION" in
    start) start_rules ;;
    stop)  stop_rules ;;
    *)
        echo "用法: $0 {start|stop} [网卡名] [丢包%] [延迟] [抖动]" >&2
        exit 1
        ;;
esac
