// master.go — Stage 1 真机适配版地面站 Master（Go，零第三方依赖）。
//
// HTTP 接口（与 Stage 0 兼容，worker.py 零改动）：
//
//	POST /api/v1/heartbeat   接收 Worker 心跳 JSON
//	GET  /api/v1/nodes       查询节点表：{"nodes":[...]}（含 miss_count / backoff_secs）
//	GET  /metrics            Prometheus 文本格式指标
//
// 真机适配（相对 Stage 0 的变化）：
//  1. 基于经过时间计算丢包数：miss = floor(elapsed / 心跳周期)，超过 maxMiss 个周期判离线，
//     避免 ticker 相位与心跳抖动导致 MissCount 反复清零而永不判离线（或误判）。
//  2. 离线节点指数退避探测日志，1s -> 2s -> ... -> 60s；超过保留期后清理离线节点防内存膨胀。
//  3. ANSI 彩色终端日志：绿=上线，红=离线，黄=退避探测（--no-color 或 NO_COLOR=1 关闭）。
//  4. HTTP 防护：限制 body 大小、设置 Read/Write/Idle 超时、限制最大注册节点数。
//
// 运行：go build -o master . && ./master [-addr :8080]
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	defaultAddr    = ":8080"
	heartbeatEvery = time.Second      // worker 上报周期
	maxMiss        = 3                // 超过 maxMiss 个心跳周期未收到心跳判离线
	backoffBase    = 1 * time.Second  // 指数退避初始值
	backoffMax     = 60 * time.Second // 退避上限
	offlineRetain  = 10 * time.Minute // 离线节点在表中的最长保留时间（超时清理）
	maxNodes       = 1024             // 最大注册节点数上限
	maxBodyBytes   = 64 << 10         // 单次心跳 JSON 最大 64 KiB
	sweepInterval  = 500 * time.Millisecond
)

/* ANSI 颜色 */
const (
	cReset  = "\033[0m"
	cGreen  = "\033[32m"
	cYellow = "\033[33m"
	cRed    = "\033[31m"
)

var noColor = flag.Bool("no-color", os.Getenv("NO_COLOR") != "", "disable ANSI colors")

func paint(c, s string) string {
	if *noColor {
		return s
	}
	return c + s + cReset
}

/* ---------- 数据模型 ---------- */

type Heartbeat struct {
	NodeID   string    `json:"node_id"`
	TS       float64   `json:"ts"`
	Attitude *Attitude `json:"attitude"`
	GPS      *GPS      `json:"gps"`
	Battery  *Battery  `json:"battery"`
}

type Attitude struct {
	Roll  float64 `json:"roll"`
	Pitch float64 `json:"pitch"`
	Yaw   float64 `json:"yaw"`
}

type GPS struct {
	Lat     float64 `json:"lat"`
	Lon     float64 `json:"lon"`
	Alt     float64 `json:"alt"`
	FixType int     `json:"fix_type"`
}

type Battery struct {
	Remaining int  `json:"remaining"`
	Low       bool `json:"low"`
}

type Node struct {
	ID          string     `json:"id"`
	Status      string     `json:"status"` // online / offline
	MissCount   int        `json:"miss_count"`
	BackoffSecs int        `json:"backoff_secs"`
	NextProbe   time.Time  `json:"next_probe"`
	LastSeen    time.Time  `json:"last_seen"`
	LastBeat    *Heartbeat `json:"last_beat,omitempty"`
}

type Registry struct {
	mu    sync.Mutex
	nodes map[string]*Node
	now   func() time.Time // 可注入时钟，便于测试
}

func NewRegistry() *Registry {
	return &Registry{nodes: make(map[string]*Node), now: time.Now}
}

/* 收到心跳：状态回 online，丢包计数清零，退避复位。
 * 新节点超过 maxNodes 上限时返回 false（已存在节点更新不受影响）。 */
func (r *Registry) upsert(hb Heartbeat) bool {
	r.mu.Lock()
	defer r.mu.Unlock()

	n, ok := r.nodes[hb.NodeID]
	if !ok {
		if len(r.nodes) >= maxNodes {
			return false
		}
		n = &Node{ID: hb.NodeID}
		r.nodes[hb.NodeID] = n
	}
	wasOnline := n.Status == "online"

	n.Status = "online"
	n.MissCount = 0
	n.BackoffSecs = 0
	n.NextProbe = time.Time{}
	n.LastSeen = r.now()
	n.LastBeat = &hb

	if !wasOnline {
		fmt.Println(paint(cGreen, fmt.Sprintf("[registry] node %s ONLINE", hb.NodeID)))
	}
	return true
}

/*
 * sweep 周期执行：
 *   - online：miss = floor(elapsed / heartbeatEvery)。相比"每跳递增/清零"，
 *     按经过时间换算不会被心跳相位与网络抖动干扰；elapsed > maxMiss*heartbeatEvery 判离线。
 *   - offline：指数退避探测日志；离线超过 offlineRetain 后从表中移除，避免无限增长。
 */
func (r *Registry) sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	for id, n := range r.nodes {
		switch n.Status {
		case "online":
			elapsed := now.Sub(n.LastSeen)
			n.MissCount = int(elapsed / heartbeatEvery)
			if elapsed > maxMiss*heartbeatEvery {
				n.Status = "offline"
				n.BackoffSecs = 1
				n.NextProbe = now.Add(backoffBase)
				fmt.Println(paint(cRed, fmt.Sprintf(
					"[registry] node %s OFFLINE (no heartbeat for %.1fs)", id, elapsed.Seconds())))
			}

		case "offline":
			if now.Sub(n.LastSeen) > offlineRetain {
				delete(r.nodes, id)
				fmt.Println(paint(cYellow, fmt.Sprintf(
					"[registry] node %s expired after %.0fm offline, removed", id, offlineRetain.Minutes())))
				continue
			}
			if now.Before(n.NextProbe) {
				continue
			}
			// 探测时刻到：翻倍退避并封顶，打印当前状态
			n.BackoffSecs *= 2
			if n.BackoffSecs > int(backoffMax.Seconds()) {
				n.BackoffSecs = int(backoffMax.Seconds())
			}
			n.NextProbe = now.Add(time.Duration(n.BackoffSecs) * time.Second)
			fmt.Println(paint(cYellow, fmt.Sprintf(
				"[probe] node %s still offline, next retry in %ds", id, n.BackoffSecs)))
		}
	}
}

func (r *Registry) snapshot() []Node {
	r.mu.Lock()
	defer r.mu.Unlock()

	out := make([]Node, 0, len(r.nodes))
	for _, n := range r.nodes {
		out = append(out, *n)
	}
	return out
}

/* ---------- HTTP ---------- */

func heartbeatHandler(r *Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodPost {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		req.Body = http.MaxBytesReader(w, req.Body, maxBodyBytes)
		var hb Heartbeat
		if err := json.NewDecoder(req.Body).Decode(&hb); err != nil {
			http.Error(w, "bad json or body too large", http.StatusBadRequest)
			return
		}
		if hb.NodeID == "" || len(hb.NodeID) > 128 {
			http.Error(w, "node_id required (1..128 chars)", http.StatusBadRequest)
			return
		}
		if !r.upsert(hb) {
			http.Error(w, "too many registered nodes", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		fmt.Fprint(w, `{"status":"ok"}`)
	}
}

func nodesHandler(r *Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		// 与 Stage 0 保持一致的 {"nodes":[...]} 包装格式
		_ = json.NewEncoder(w).Encode(map[string]any{"nodes": r.snapshot()})
	}
}

/* ---------- metrics ---------- */

// promQuote 按 Prometheus 文本格式规范转义 label 值（仅转义 \、"、换行，不能用 Go %q）。
func promQuote(s string) string {
	r := strings.NewReplacer(`\`, `\\`, `"`, `\"`, "\n", `\n`)
	return `"` + r.Replace(s) + `"`
}

func metricsHandler(r *Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		r.mu.Lock()
		defer r.mu.Unlock()

		now := r.now()
		var online, offline int
		for _, n := range r.nodes {
			if n.Status == "online" {
				online++
			} else {
				offline++
			}
		}

		var sb strings.Builder
		fmt.Fprint(&sb, "# HELP fanet_nodes_online 在线节点数\n# TYPE fanet_nodes_online gauge\n")
		fmt.Fprintf(&sb, "fanet_nodes_online %d\n", online)
		fmt.Fprint(&sb, "# HELP fanet_nodes_offline 离线节点数\n# TYPE fanet_nodes_offline gauge\n")
		fmt.Fprintf(&sb, "fanet_nodes_offline %d\n", offline)
		fmt.Fprint(&sb, "# HELP fanet_nodes_total 已注册节点总数\n# TYPE fanet_nodes_total gauge\n")
		fmt.Fprintf(&sb, "fanet_nodes_total %d\n", len(r.nodes))

		fmt.Fprint(&sb, "# HELP fanet_node_status 节点在线状态(1在线/0离线)\n# TYPE fanet_node_status gauge\n")
		fmt.Fprint(&sb, "# HELP fanet_node_miss_count 估算连续丢失心跳次数\n# TYPE fanet_node_miss_count gauge\n")
		fmt.Fprint(&sb, "# HELP fanet_node_backoff_secs 当前退避秒数\n# TYPE fanet_node_backoff_secs gauge\n")
		fmt.Fprint(&sb, "# HELP fanet_node_last_seen_ago 距上次心跳秒数\n# TYPE fanet_node_last_seen_ago gauge\n")

		for id, n := range r.nodes {
			state := 0
			if n.Status == "online" {
				state = 1
			}
			lbl := promQuote(id)
			fmt.Fprintf(&sb, "fanet_node_status{id=%s} %d\n", lbl, state)
			fmt.Fprintf(&sb, "fanet_node_miss_count{id=%s} %d\n", lbl, n.MissCount)
			fmt.Fprintf(&sb, "fanet_node_backoff_secs{id=%s} %d\n", lbl, n.BackoffSecs)
			// 在线/离线都输出，保证 Prometheus 时序连续不中断
			fmt.Fprintf(&sb, "fanet_node_last_seen_ago{id=%s} %.3f\n",
				lbl, now.Sub(n.LastSeen).Seconds())
		}

		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		_, _ = w.Write([]byte(sb.String()))
	}
}

func newMux(r *Registry) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/heartbeat", heartbeatHandler(r))
	mux.HandleFunc("/api/v1/nodes", nodesHandler(r))
	mux.HandleFunc("/metrics", metricsHandler(r))
	return mux
}

func main() {
	addr := flag.String("addr", defaultAddr, "HTTP listen address")
	flag.Parse()

	reg := NewRegistry()
	go func() {
		t := time.NewTicker(sweepInterval)
		defer t.Stop()
		for range t.C {
			reg.sweep()
		}
	}()

	srv := &http.Server{
		Addr:              *addr,
		Handler:           newMux(reg),
		ReadHeaderTimeout: 2 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       15 * time.Second,
	}
	fmt.Println(paint(cGreen, fmt.Sprintf("[master] listening on %s (maxMiss=%d)", *addr, maxMiss)))
	log.Fatal(srv.ListenAndServe())
}
