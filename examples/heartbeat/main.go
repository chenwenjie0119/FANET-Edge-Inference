// heartbeat: 基于 UDP 组播的最小节点发现/心跳示例。
// 每个节点加入同一组播组，周期性广播自己的 ID/Role，并维护存活成员表。
// 生产环境建议替换为 hashicorp/memberlist（见 docs/03-distributed-compute.md）。
//
// 环境变量：
//
//	NODE_ID   节点 ID（默认 hostname）
//	NODE_ROLE 角色（默认 uav）
//	IFACE     组播收发绑定的网卡名（如 wlan1 / bat0；默认系统路由接口）
package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"sort"
	"time"
)

const (
	groupAddr     = "239.255.42.99:7946"
	interval      = 1 * time.Second
	timeout       = 5 * time.Second
	printInterval = 5 * time.Second // 无成员变化时最长 5s 汇总打印一次，避免 N 节点 O(N^2) 刷屏
)

// Announce 是节点广播的报文。
type Announce struct {
	ID   string `json:"id"`
	Role string `json:"role"`
	Seq  uint64 `json:"seq"`
	At   int64  `json:"at"`
}

// pruneAndList 剔除超时成员并返回排序后的存活 ID 列表（排序保证输出可比对）。
func pruneAndList(peers map[string]time.Time, now time.Time) []string {
	alive := make([]string, 0, len(peers))
	for pid, last := range peers {
		if now.Sub(last) > timeout {
			delete(peers, pid)
			continue
		}
		alive = append(alive, pid)
	}
	sort.Strings(alive)
	return alive
}

func main() {
	id := os.Getenv("NODE_ID")
	if id == "" {
		id, _ = os.Hostname()
	}
	role := os.Getenv("NODE_ROLE")
	if role == "" {
		role = "uav"
	}

	var iface *net.Interface
	if ifname := os.Getenv("IFACE"); ifname != "" {
		var err error
		iface, err = net.InterfaceByName(ifname)
		if err != nil {
			fatal(fmt.Errorf("IFACE=%s: %w", ifname, err))
		}
	}

	addr, err := net.ResolveUDPAddr("udp4", groupAddr)
	if err != nil {
		fatal(err)
	}

	conn, err := net.ListenMulticastUDP("udp4", iface, addr)
	if err != nil {
		fatal(err)
	}
	defer conn.Close()
	// 限制组播 TTL=1（本链路），减小跨路由洪泛（默认即为 1，此处显式注释意图）

	// 周期广播心跳（独立 goroutine）
	go func() {
		var seq uint64
		t := time.NewTicker(interval)
		defer t.Stop()
		for range t.C {
			seq++
			msg, _ := json.Marshal(Announce{ID: id, Role: role, Seq: seq, At: time.Now().UnixMilli()})
			if _, err := conn.WriteToUDP(msg, addr); err != nil {
				fmt.Fprintln(os.Stderr, "send:", err)
			}
		}
	}()

	peers := map[string]time.Time{}
	buf := make([]byte, 65507)
	lastPrint := time.Time{}

	for {
		_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		n, _, err := conn.ReadFromUDP(buf)
		now := time.Now()

		aliveChanged := false
		if err == nil {
			var a Announce
			if uerr := json.Unmarshal(buf[:n], &a); uerr == nil && a.ID != "" {
				if _, seen := peers[a.ID]; !seen {
					aliveChanged = true
				}
				peers[a.ID] = now
			}
		} else {
			var ne net.Error
			if !errors.As(err, &ne) || !ne.Timeout() {
				// 非超时读错误（如接口暂时中断）短暂退避后继续，不刷 panic
				time.Sleep(200 * time.Millisecond)
			}
		}

		// 超时或收到包时都清理过期成员（原实现只在收到包时清理，剩自己时永不清理）
		before := len(peers)
		alive := pruneAndList(peers, now)
		if len(peers) != before {
			aliveChanged = true
		}
		if now.Sub(lastPrint) >= printInterval ||
			(aliveChanged && now.Sub(lastPrint) >= 500*time.Millisecond) {
			fmt.Printf("node=%s alive(%d)=%v\n", id, len(alive), alive)
			lastPrint = now
		}
	}
}

func fatal(err error) {
	fmt.Fprintln(os.Stderr, "fatal:", err)
	os.Exit(1)
}
