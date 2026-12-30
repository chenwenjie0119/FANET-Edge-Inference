// master: Stage 0 地面站 Master。
//
// HTTP :8080（可用 -addr 覆盖）
//
//	POST /api/v1/heartbeat  接收 Worker 心跳 JSON（worker.py）
//	GET  /api/v1/nodes      查询在线节点表：{"nodes":[...]}
//
// 超过 3 秒未收到心跳 -> 标记 offline；离线超过 10 分钟自动清理节点条目。
// 零第三方依赖，标准库 net/http 即可。
package main

import (
	"encoding/json"
	"flag"
	"fmt"
	"log"
	"net/http"
	"sync"
	"time"
)

const (
	defaultAddr   = ":8080"
	offlineAfter  = 3 * time.Second
	offlineRetain = 10 * time.Minute
	maxNodes      = 1024
	maxBodyBytes  = 64 << 10
	sweepEvery    = 500 * time.Millisecond
)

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
	ID       string     `json:"id"`
	Status   string     `json:"status"` // online / offline
	LastSeen time.Time  `json:"last_seen"`
	LastBeat *Heartbeat `json:"last_beat"`
}

type Registry struct {
	mu    sync.Mutex
	nodes map[string]*Node
	now   func() time.Time
}

func NewRegistry() *Registry {
	return &Registry{nodes: make(map[string]*Node), now: time.Now}
}

// upsert 记录一次心跳，节点立即置为 online；超出节点数上限且为新节点时返回 false。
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
	n.Status = "online"
	n.LastSeen = r.now()
	n.LastBeat = &hb
	return true
}

// sweep 扫描超时节点，online -> offline 打印一次；离线超期节点清理。
func (r *Registry) sweep() {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	for id, n := range r.nodes {
		if n.Status == "online" && now.Sub(n.LastSeen) > offlineAfter {
			n.Status = "offline"
			fmt.Printf("[registry] node %s OFFLINE (no heartbeat > %s)\n", id, offlineAfter)
		} else if n.Status == "offline" && now.Sub(n.LastSeen) > offlineRetain {
			delete(r.nodes, id)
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

func heartbeatHandler(reg *Registry) http.HandlerFunc {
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
		if !reg.upsert(hb) {
			http.Error(w, "too many registered nodes", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"status": "ok",
			"node":   hb.NodeID,
			"nodes":  len(reg.snapshot()),
		})
	}
}

func nodesHandler(reg *Registry) http.HandlerFunc {
	return func(w http.ResponseWriter, req *http.Request) {
		if req.Method != http.MethodGet {
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"nodes": reg.snapshot()})
	}
}

func newMux(reg *Registry) *http.ServeMux {
	mux := http.NewServeMux()
	mux.HandleFunc("/api/v1/heartbeat", heartbeatHandler(reg))
	mux.HandleFunc("/api/v1/nodes", nodesHandler(reg))
	return mux
}

func main() {
	addr := flag.String("addr", defaultAddr, "HTTP listen address")
	flag.Parse()

	reg := NewRegistry()
	go func() {
		t := time.NewTicker(sweepEvery)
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
	log.Println("master listening on", *addr)
	log.Fatal(srv.ListenAndServe())
}
