package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSweepJitterDoesNotResetMissAndOfflineAfterTimeout(t *testing.T) {
	reg := NewRegistry()
	base := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	now := base
	reg.now = func() time.Time { return now }

	reg.upsert(Heartbeat{NodeID: "uav-1"})
	// 模拟心跳在 1.5s 后到达：经历 2s 点 sweep 时 elapsed=2s -> miss=2，但不应判离线
	now = base.Add(1500 * time.Millisecond)
	reg.upsert(Heartbeat{NodeID: "uav-1"})
	now = base.Add(3000 * time.Millisecond) // elapsed = 1.5s
	reg.sweep()
	snap := reg.snapshot()
	if len(snap) != 1 || snap[0].MissCount != 1 || snap[0].Status != "online" {
		t.Fatalf("expected miss=1 online, got %+v", snap)
	}

	// 超过 3s 无心跳 -> offline
	now = base.Add(4700 * time.Millisecond) // elapsed = 3.2s
	reg.sweep()
	snap = reg.snapshot()
	if snap[0].Status != "offline" {
		t.Fatalf("expected offline after >3s silence, got %s", snap[0].Status)
	}
}

func TestOfflineNodeRetentionCleanup(t *testing.T) {
	reg := NewRegistry()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	reg.now = func() time.Time { return now }
	reg.upsert(Heartbeat{NodeID: "uav-old"})

	now = now.Add(4 * time.Second)
	reg.sweep() // -> offline
	now = now.Add(offlineRetain + time.Second)
	reg.sweep() // -> expired

	if got := len(reg.snapshot()); got != 0 {
		t.Fatalf("expected expired offline node removed, got %d nodes", got)
	}
}

func TestNodesEndpointEnvelopeAndMethods(t *testing.T) {
	reg := NewRegistry()
	reg.upsert(Heartbeat{NodeID: "uav-1"})
	srv := httptest.NewServer(newMux(reg))
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/api/v1/nodes")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Nodes []Node `json:"nodes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		t.Fatalf("response is not {\"nodes\":[...]} envelope: %v", err)
	}
	if len(body.Nodes) != 1 || body.Nodes[0].ID != "uav-1" {
		t.Fatalf("unexpected nodes: %+v", body.Nodes)
	}

	req, _ := http.NewRequest(http.MethodPost, srv.URL+"/api/v1/nodes", nil)
	resp2, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp2.Body.Close()
	if resp2.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("expected 405 on POST /api/v1/nodes, got %d", resp2.StatusCode)
	}
}

func TestHeartbeatOversizedBodyRejectedAndMaxNodes(t *testing.T) {
	reg := NewRegistry()
	srv := httptest.NewServer(newMux(reg))
	defer srv.Close()

	big := `{"node_id":"x","pad":"` + strings.Repeat("a", maxBodyBytes+1024) + `"}`
	resp, err := http.Post(srv.URL+"/api/v1/heartbeat", "application/json", bytes.NewBufferString(big))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 for oversized body, got %d", resp.StatusCode)
	}

	for i := 0; i < maxNodes; i++ {
		id := fmt.Sprintf("node-%04d", i)
		reg.nodes[id] = &Node{ID: id, Status: "online", LastSeen: time.Now()}
	}
	// 直接验证 upsert 容量上限
	if reg.upsert(Heartbeat{NodeID: "overflow-node"}) {
		t.Fatal("expected upsert to reject new node beyond maxNodes")
	}
	if !reg.upsert(Heartbeat{NodeID: reg.snapshot()[0].ID}) {
		t.Fatal("existing node update must still succeed at maxNodes")
	}
}

func TestPromQuoteEscapesPerPrometheusSpec(t *testing.T) {
	got := promQuote(`a"b\c` + "\n" + `中文`)
	want := `"a\"b\\c\n中文"`
	if got != want {
		t.Fatalf("promQuote(%q) = %s, want %s", `a"b\c`+"\n"+`中文`, got, want)
	}
}
