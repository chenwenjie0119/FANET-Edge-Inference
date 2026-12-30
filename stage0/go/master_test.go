package main

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestRegistryOnlineOfflineAndExpiry(t *testing.T) {
	reg := NewRegistry()
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	reg.now = func() time.Time { return now }

	reg.upsert(Heartbeat{NodeID: "uav-1"})
	now = now.Add(offlineAfter + time.Millisecond)
	reg.sweep()
	if got := reg.snapshot()[0].Status; got != "offline" {
		t.Fatalf("expected offline, got %s", got)
	}
	now = now.Add(offlineRetain)
	reg.sweep()
	if len(reg.snapshot()) != 0 {
		t.Fatal("expected offline node cleaned up after retention")
	}
}

func TestStage0Endpoints(t *testing.T) {
	reg := NewRegistry()
	srv := httptest.NewServer(newMux(reg))
	defer srv.Close()

	resp, err := http.Post(srv.URL+"/api/v1/heartbeat", "application/json",
		strings.NewReader(`{"node_id":"uav-1"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("heartbeat status = %d", resp.StatusCode)
	}

	resp, err = http.Get(srv.URL + "/api/v1/nodes")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var body struct {
		Nodes []Node `json:"nodes"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil || len(body.Nodes) != 1 {
		t.Fatalf("nodes envelope invalid: %+v err=%v", body, err)
	}
}
