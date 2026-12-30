#!/usr/bin/env python3
"""Stage 0 / Stage 1 机载采集 Worker（Python）。

监听 UDP MAVLink（默认 14550），实时提取姿态/GPS/电量，转 JSON，
每 1 秒通过后台线程（持久 HTTP 连接 + 有界队列）上报到 Go Master 的 /api/v1/heartbeat。

安全与弱网设计：
  - 默认只告警不自动返航；只有显式传 --enable-rtl 才会在低电量时发送 RTL，
    并带 COMMAND_ACK 确认、超时有限重发与恢复迟滞。
  - HTTP 上报在独立守护线程中进行，弱网超时/重连不会卡住 MAVLink 采集主循环；
    队列满时丢弃最旧的待发包，始终优先发送最新遥测。
  - 遥测字段带时效性：某类消息超过 --stale-after 秒未更新则对应字段置 None，
    不会拿旧坐标冒充实时位置。
  - 启动与运行期心跳等待均有超时并自动重试，飞控未开机/重启不永久卡死。
  - 过滤非目标系统（默认只收飞控握手得到的 target_system，或用 --target-system 指定），
    避免多机共享链路时把两架飞机的数据拼成一架。多机请为每架飞机各起一个 worker
    （各自独立监听端口或经 mavlink-router 分流，并指定不同 --node-id / --target-system）。

依赖: pip install -r requirements.txt  （HTTP 用标准库 http.client，零额外依赖）
用法: python3 worker.py [--endpoint udpin:0.0.0.0:14550] [--master http://127.0.0.1:8080] [--node-id uav-sitl-0]
"""
import argparse
import http.client
import json
import os
import queue
import threading
import time
import urllib.parse

RED = "\033[91m"
YELLOW = "\033[33m"
RESET = "\033[0m"


def _env_int(name: str, default: int) -> int:
    """读取环境变量为整数，非法值时回退默认值（不打断启动）。"""
    try:
        return int(os.environ.get(name, str(default)))
    except ValueError:
        print(f"invalid {name} env, using default {default}", flush=True)
        return default


BATTERY_WARN = _env_int("BATTERY_WARN", 20)


def log_red(msg: str) -> None:
    print(f"{RED}{msg}{RESET}", flush=True)


def log_warn(msg: str) -> None:
    print(f"{YELLOW}{msg}{RESET}", flush=True)


def battery_is_low(sys_msg, warn_pct: int) -> bool:
    """电量在 [0, warn_pct) 区间判低电量；-1（未知）不误判。"""
    return sys_msg is not None and 0 <= sys_msg.battery_remaining < warn_pct


def build_payload(node_id: str, att, pos, sys, battery_warn: int = BATTERY_WARN,
                  sys_id=None, ages_ms: dict | None = None) -> dict:
    payload = {
        "node_id": node_id,
        "ts": time.time(),
        "attitude": {
            "roll": att.roll,
            "pitch": att.pitch,
            "yaw": att.yaw,
        } if att else None,
        "gps": {
            "lat": pos.lat / 1e7,
            "lon": pos.lon / 1e7,
            "alt": pos.alt / 1e3,
            "fix_type": pos.fix_type,
        } if pos else None,
        "battery": {
            "remaining": sys.battery_remaining if sys else -1,
            "low": battery_is_low(sys, battery_warn),
        },
    }
    if sys_id is not None:
        payload["sys_id"] = sys_id
    if ages_ms is not None:
        payload["telemetry_age_ms"] = ages_ms
    return payload


def post_heartbeat(master: str, payload: dict, timeout: float = 2.0) -> str:
    """单次 HTTP POST（供外部调用/测试兼容保留）。生产主循环使用 HeartbeatPoster 长连接。"""
    req_url = master.rstrip("/") + "/api/v1/heartbeat"
    body = json.dumps(payload).encode("utf-8")
    parts = urllib.parse.urlsplit(req_url)
    conn_cls = http.client.HTTPSConnection if parts.scheme == "https" else http.client.HTTPConnection
    port = parts.port or (443 if parts.scheme == "https" else 80)
    conn = conn_cls(parts.hostname, port, timeout=timeout)
    path = parts.path or "/api/v1/heartbeat"
    try:
        conn.request("POST", path, body=body, headers={"Content-Type": "application/json"})
        resp = conn.getresponse()
        data = resp.read().decode("utf-8", errors="replace")
        if resp.status != 200:
            raise RuntimeError(f"HTTP {resp.status}: {data}")
        return data
    finally:
        conn.close()


class HeartbeatPoster:
    """后台心跳发送器：持久 HTTP 连接 + 有界队列（满时丢旧保新），绝不阻塞采集主循环。"""

    def __init__(self, master: str, timeout: float = 2.0, maxsize: int = 4, post_func=None):
        master = master.rstrip("/")
        parts = urllib.parse.urlsplit(master)
        if parts.scheme not in ("http", "https") or not parts.hostname:
            raise ValueError(f"invalid master URL: {master!r}")
        self._host = parts.hostname
        self._port = parts.port or (443 if parts.scheme == "https" else 80)
        self._https = parts.scheme == "https"
        self._path = (parts.path or "") + "/api/v1/heartbeat"
        self._timeout = timeout
        self._post_func = post_func  # 测试注入用：f(payload) -> str
        self._q: queue.Queue = queue.Queue(maxsize=maxsize)
        self._stop = threading.Event()
        self._conn = None
        self.sent = 0
        self.failed = 0
        self.dropped = 0
        self._thread = threading.Thread(target=self._run, name="heartbeat-poster", daemon=True)
        self._thread.start()

    def submit(self, payload: dict) -> None:
        try:
            self._q.put_nowait(payload)
        except queue.Full:
            try:
                self._q.get_nowait()
                self.dropped += 1
            except queue.Empty:
                pass
            try:
                self._q.put_nowait(payload)
            except queue.Full:
                self.dropped += 1

    def _send_one(self, payload: dict) -> None:
        if self._post_func is not None:
            self._post_func(payload)
            return
        body = json.dumps(payload).encode("utf-8")
        try:
            if self._conn is None:
                cls = http.client.HTTPSConnection if self._https else http.client.HTTPConnection
                self._conn = cls(self._host, self._port, timeout=self._timeout)
            self._conn.request("POST", self._path, body=body,
                               headers={"Content-Type": "application/json"})
            resp = self._conn.getresponse()
            data = resp.read()
            if resp.status != 200:
                raise RuntimeError(f"HTTP {resp.status}: {data[:200]!r}")
        except Exception:
            # 连接可能已失效（对端重启/弱网断链），丢弃连接下次重建
            self._close_conn()
            raise

    def _close_conn(self) -> None:
        if self._conn is not None:
            try:
                self._conn.close()
            except Exception:
                pass
            self._conn = None

    def _run(self) -> None:
        while not self._stop.is_set():
            try:
                payload = self._q.get(timeout=0.2)
            except queue.Empty:
                continue
            try:
                self._send_one(payload)
                self.sent += 1
            except Exception as e:  # 心跳失败绝不打断采集
                self.failed += 1
                if self.failed == 1 or self.failed % 10 == 0:
                    print(f"heartbeat failed (count={self.failed}, dropped={self.dropped}): {e}",
                          flush=True)
            finally:
                self._q.task_done()

    def close(self, timeout: float = 3.0) -> None:
        self._stop.set()
        self._thread.join(timeout=timeout)
        self._close_conn()


class RTLGuard:
    """低电量返航状态机：默认关闭；开启后带冷却、恢复迟滞与 ACK 超时有限重发。"""

    def __init__(self, enabled: bool = False, warn_pct: int = BATTERY_WARN,
                 hysteresis: int = 5, cooldown_s: float = 60.0,
                 ack_timeout_s: float = 3.0, max_retries: int = 2):
        self.enabled = enabled
        self.warn_pct = warn_pct
        self.hysteresis = hysteresis
        self.cooldown_s = cooldown_s
        self.ack_timeout_s = ack_timeout_s
        self.max_retries = max_retries
        self.latched = False       # 本轮低电量是否已经发过 RTL
        self.last_send_mono = -1e18
        self.pending = False       # 已发送、等待 ACK
        self.pending_since = 0.0
        self.retries = 0

    def on_heartbeat_ack(self, command, result, mavlink_cmd_rtl: int) -> bool:
        """若收到匹配的 COMMAND_ACK，清除 pending。返回是否匹配处理。"""
        if command == mavlink_cmd_rtl and self.pending:
            if result == 0:  # MAV_RESULT_ACCEPTED
                self.pending = False
                self.retries = 0
            return True
        return False

    def should_send_rtl(self, low: bool, battery_remaining: int, now_mono: float) -> str:
        """返回 'send' / 'retry' / 'none'。"""
        if not self.enabled:
            return "none"

        # 恢复迟滞：电量回升到 warn + hysteresis 以上才解除锁存，避免阈值抖动反复触发
        if self.latched and battery_remaining >= self.warn_pct + self.hysteresis:
            self.latched = False
            self.pending = False
            self.retries = 0
            print("battery recovered above hysteresis, RTL guard reset", flush=True)

        # 等待 ACK 超时后的有限重发
        if self.pending:
            if now_mono - self.pending_since >= self.ack_timeout_s:
                if self.retries < self.max_retries and low:
                    self.retries += 1
                    self.pending_since = now_mono
                    return "retry"
                self.pending = False  # 超过重试上限或电量已恢复，放弃重发
            return "none"

        if not low or self.latched:
            return "none"
        if now_mono - self.last_send_mono < self.cooldown_s:
            return "none"
        return "send"

    def mark_sent(self, now_mono: float) -> None:
        self.latched = True
        self.pending = True
        self.pending_since = now_mono
        self.last_send_mono = now_mono


def _send_rtl_command(conn, mavlink_mod) -> None:
    conn.mav.command_long_send(
        conn.target_system, conn.target_component,
        mavlink_mod.MAV_CMD_NAV_RETURN_TO_LAUNCH,
        0, 0, 0, 0, 0, 0, 0, 0,
    )


def main() -> None:
    from pymavlink import mavutil  # 延迟导入：未装 pymavlink 时也能导入本模块做单元测试

    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    # 默认 udpin:（监听模式）：网关是单向 sendto，接收方必须先监听该端口
    parser.add_argument("--endpoint", default="udpin:0.0.0.0:14550")
    parser.add_argument("--master", default="http://127.0.0.1:8080")
    parser.add_argument("--node-id", default=os.environ.get("NODE_ID", "uav-sitl-0"))
    parser.add_argument("--interval", type=float, default=1.0, help="心跳上报周期（秒）")
    parser.add_argument("--http-timeout", type=float, default=2.0, help="单次 HTTP 上报超时（秒）")
    parser.add_argument("--stale-after", type=float, default=5.0, help="遥测超过该秒数未更新则置空")
    parser.add_argument("--target-system", type=int, default=0,
                        help="只采集指定 MAVLink sysid；默认 0 表示自动锁定握手到的飞控 sysid")
    parser.add_argument("--battery-warn", type=int, default=BATTERY_WARN, help="低电量告警阈值(%%)")
    parser.add_argument("--enable-rtl", action="store_true",
                        help="显式开启低电量自动返航（默认只告警不控机）")
    args = parser.parse_args()

    poster = HeartbeatPoster(args.master, timeout=args.http_timeout)
    conn = None
    try:
        conn = mavutil.mavlink_connection(args.endpoint)
        # 启动等待心跳：超时重试而不是永久卡死
        while True:
            hb = conn.wait_heartbeat(timeout=10)
            if hb is not None:
                break
            log_warn("[worker] waiting for flight controller heartbeat (10s timeout, retrying)...")
        print(
            f"connected to flight controller: sys={conn.target_system} comp={conn.target_component}",
            flush=True,
        )
        target_sys = args.target_system if args.target_system > 0 else conn.target_system

        rtl = RTLGuard(enabled=args.enable_rtl, warn_pct=args.battery_warn)
        rtl_cmd = mavutil.mavlink.MAV_CMD_NAV_RETURN_TO_LAUNCH
        mav_result_accepted = mavutil.mavlink.MAV_RESULT_ACCEPTED

        latest = {"ATTITUDE": None, "GLOBAL_POSITION_INT": None, "SYS_STATUS": None}
        last_rx = {"ATTITUDE": None, "GLOBAL_POSITION_INT": None, "SYS_STATUS": None}
        last_post = 0.0
        prev_low_warn = False

        while True:
            msg = conn.recv_match(
                type=["ATTITUDE", "GLOBAL_POSITION_INT", "SYS_STATUS", "COMMAND_ACK"],
                blocking=True, timeout=0.5,
            )
            now_mono = time.monotonic()

            if msg is not None and msg.get_srcSystem() == target_sys:
                t = msg.get_type()
                if t == "COMMAND_ACK":
                    if msg.command == rtl_cmd and msg.result != mav_result_accepted:
                        log_warn(f"[RTL] command rejected/denied (result={msg.result}), resetting latch")
                        rtl.pending = False
                        rtl.latched = False
                    else:
                        rtl.on_heartbeat_ack(msg.command, msg.result, rtl_cmd)
                elif t in latest:
                    latest[t] = msg
                    last_rx[t] = now_mono

            # 周期到点即上报（即使收不到 MAVLink 也按时发，字段按陈旧程度置 None）
            if now_mono - last_post >= args.interval:
                last_post = now_mono
                stale_after = args.stale_after

                def fresh(key):
                    ts = last_rx[key]
                    if latest[key] is None or ts is None or now_mono - ts > stale_after:
                        return None
                    return latest[key]

                att = fresh("ATTITUDE")
                pos = fresh("GLOBAL_POSITION_INT")
                sys_msg = fresh("SYS_STATUS")
                ages = {
                    k.lower(): round((now_mono - last_rx[k]) * 1000, 1)
                    for k in last_rx if last_rx[k] is not None
                }
                payload = build_payload(args.node_id, att, pos, sys_msg,
                                        battery_warn=args.battery_warn,
                                        sys_id=target_sys, ages_ms=ages)
                print(json.dumps(payload, ensure_ascii=False), flush=True)

                low = battery_is_low(sys_msg, args.battery_warn)
                if low and not prev_low_warn:
                    log_red(f"[LOW BATTERY] remaining={sys_msg.battery_remaining}% "
                            f"(threshold={args.battery_warn}%, rtl_enabled={args.enable_rtl})")
                prev_low_warn = low

                action = rtl.should_send_rtl(low, payload["battery"]["remaining"], now_mono)
                if action in ("send", "retry"):
                    try:
                        _send_rtl_command(conn, mavutil.mavlink)
                        if action == "send":
                            rtl.mark_sent(now_mono)
                        log_red(f"[RTL] MAV_CMD_NAV_RETURN_TO_LAUNCH {action} sent")
                    except Exception as e:
                        print(f"rtl command failed: {e}", flush=True)
                        rtl.pending = False

                poster.submit(payload)
    finally:
        poster.close()
        if conn is not None and hasattr(conn, "close"):
            try:
                conn.close()
            except Exception:
                pass


if __name__ == "__main__":
    try:
        main()
    except KeyboardInterrupt:
        print("\nWorker stopped.", flush=True)
