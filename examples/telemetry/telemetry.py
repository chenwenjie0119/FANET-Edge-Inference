#!/usr/bin/env python3
"""读取 PX4 SITL / 真机 UDP MAVLink 遥测（姿态、GPS、电量）。

用法:
    pip install -r requirements.txt
    python3 telemetry.py --endpoint udpin:0.0.0.0:14550

端点前缀: udpin: 是监听模式（C 网关 / mavlink-router 主动发来即可收到），
udp: 是客户端模式（自己不监听，只在对方是 server 时才可用）。
"""
import argparse

from pymavlink import mavutil


def main():
    parser = argparse.ArgumentParser()
    # 默认监听模式: C 网关是单向 sendto，接收端必须先占住端口才能收到
    parser.add_argument("--endpoint", default="udpin:0.0.0.0:14550",
                        help="MAVLink 端点，如 udpin:0.0.0.0:14550 或 /dev/ttyS0")
    args = parser.parse_args()

    conn = mavutil.mavlink_connection(args.endpoint)
    conn.wait_heartbeat()
    print(f"connected: sys={conn.target_system} comp={conn.target_component}")

    while True:
        # blocking=True 时 recv_match 不会返回 None，无需判空分支
        msg = conn.recv_match(type=["ATTITUDE", "GLOBAL_POSITION_INT", "SYS_STATUS"], blocking=True)
        t = msg.get_type()
        if t == "ATTITUDE":
            print(f"attitude roll={msg.roll:.3f} pitch={msg.pitch:.3f} yaw={msg.yaw:.3f}")
        elif t == "GLOBAL_POSITION_INT":
            print(f"pos lat={msg.lat / 1e7:.7f} lon={msg.lon / 1e7:.7f} alt={msg.alt / 1e3:.1f}m")
        elif t == "SYS_STATUS":
            print(f"battery {msg.battery_remaining}%")


if __name__ == "__main__":
    main()
