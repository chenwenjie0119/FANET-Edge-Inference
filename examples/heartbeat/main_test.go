package main

import (
	"reflect"
	"testing"
	"time"
)

func TestPruneAndListSortsAndExpires(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 10, 0, time.UTC)
	peers := map[string]time.Time{
		"uav-3": now.Add(-1 * time.Second),
		"uav-1": now.Add(-2 * time.Second),
		"uav-2": now.Add(-6 * time.Second), // 超过 5s timeout
	}
	got := pruneAndList(peers, now)
	want := []string{"uav-1", "uav-3"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	if len(peers) != 2 {
		t.Fatalf("expired entry not removed from map: %v", peers)
	}
}
