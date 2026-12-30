#!/usr/bin/env python3
"""worker.py 单元测试（不依赖 pymavlink，可直接 python3 -m unittest 运行）。"""
import time
import unittest
from types import SimpleNamespace

import worker


class FakeSys(SimpleNamespace):
    pass


class BuildPayloadTest(unittest.TestCase):
    def test_battery_unknown_is_not_low(self):
        sys_msg = FakeSys(battery_remaining=-1)
        p = worker.build_payload("u1", None, None, sys_msg, battery_warn=20)
        self.assertFalse(p["battery"]["low"])
        self.assertIsNone(p["attitude"])
        self.assertIsNone(p["gps"])

    def test_low_battery_boundary(self):
        self.assertTrue(worker.battery_is_low(FakeSys(battery_remaining=19), 20))
        self.assertFalse(worker.battery_is_low(FakeSys(battery_remaining=20), 20))
        self.assertFalse(worker.battery_is_low(None, 20))


class RTLGuardTest(unittest.TestCase):
    def test_disabled_by_default(self):
        g = worker.RTLGuard()
        self.assertEqual(g.should_send_rtl(True, 10, 100.0), "none")

    def test_enabled_sends_once_with_cooldown_and_hysteresis(self):
        g = worker.RTLGuard(enabled=True, warn_pct=20, cooldown_s=60.0, max_retries=0)
        self.assertEqual(g.should_send_rtl(True, 15, 100.0), "send")
        g.mark_sent(100.0)
        # 电量在阈值附近抖动不会重复触发
        self.assertEqual(g.should_send_rtl(True, 20, 105.0), "none")
        self.assertEqual(g.should_send_rtl(False, 21, 110.0), "none")
        self.assertEqual(g.should_send_rtl(True, 19, 115.0), "none")
        # 电量回升超过迟滞区间 (20+5=25) 后解锁，但冷却期(60s)内仍不重发
        self.assertEqual(g.should_send_rtl(False, 26, 120.0), "none")
        self.assertEqual(g.should_send_rtl(True, 15, 130.0), "none")
        # 冷却期过后再次低电量可以重发
        self.assertEqual(g.should_send_rtl(True, 15, 165.0), "send")

    def test_ack_retry_and_success(self):
        g = worker.RTLGuard(enabled=True, warn_pct=20, ack_timeout_s=2.0, max_retries=1)
        self.assertEqual(g.should_send_rtl(True, 10, 0.0), "send")
        g.mark_sent(0.0)
        self.assertEqual(g.should_send_rtl(True, 10, 1.0), "none")
        # 超时未收到 ACK -> 重发
        self.assertEqual(g.should_send_rtl(True, 10, 2.5), "retry")
        self.assertEqual(g.should_send_rtl(True, 10, 5.0), "none")
        # 收到 ACCEPTED(0) 后清除 pending
        g.mark_sent(5.0)
        g.on_heartbeat_ack(20, 0, 20)
        self.assertFalse(g.pending)


class HeartbeatPosterTest(unittest.TestCase):
    def test_does_not_block_producer_when_post_slow(self):
        def slow_post(payload):
            time.sleep(0.2)
            return "ok"

        poster = worker.HeartbeatPoster("http://127.0.0.1:8080", timeout=1.0,
                                        maxsize=2, post_func=slow_post)
        try:
            t0 = time.monotonic()
            for i in range(10):
                poster.submit({"i": i})
            elapsed = time.monotonic() - t0
            self.assertLess(elapsed, 0.05, "submit must not block producer")
            self.assertGreater(poster.dropped, 0)
        finally:
            poster.close(timeout=1.0)

    def test_live_http_against_local_server(self):
        import json
        from http.server import BaseHTTPRequestHandler, HTTPServer

        received = []

        class H(BaseHTTPRequestHandler):
            def do_POST(self):
                length = int(self.headers.get("Content-Length", "0"))
                received.append(json.loads(self.rfile.read(length)))
                self.send_response(200)
                self.send_header("Content-Type", "application/json")
                self.end_headers()
                self.wfile.write(b'{"status":"ok"}')

            def log_message(self, *args):
                pass

        srv = HTTPServer(("127.0.0.1", 0), H)
        import threading
        t = threading.Thread(target=srv.serve_forever, daemon=True)
        t.start()
        poster = worker.HeartbeatPoster(f"http://127.0.0.1:{srv.server_port}", timeout=1.0)
        try:
            poster.submit({"node_id": "u-test", "seq": 1})
            deadline = time.monotonic() + 2.0
            while poster.sent < 1 and time.monotonic() < deadline:
                time.sleep(0.02)
            self.assertEqual(poster.sent, 1)
            self.assertEqual(received[0]["node_id"], "u-test")
        finally:
            poster.close(timeout=1.0)
            srv.shutdown()
            srv.server_close()
            t.join(timeout=1.0)


if __name__ == "__main__":
    unittest.main()
