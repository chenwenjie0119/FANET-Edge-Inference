# Stage 1：单台真机 + 外挂树莓派

纯终端作业，无桌面环境。树莓派 Lite（Raspberry Pi OS Lite, Bookworm）。

```
[Pixhawk (PX4/ArduPilot)]
   │  UART 57600 8N1 (TELEM1 -> GPIO14/15)
   ▼
/dev/ttyAMA0  (树莓派，已释放蓝牙占用)
   │
   ▼
[mavlink_serial_gateway]  ←C 程序，双向桥
   │  sendto(127.0.0.1:14550)        ←遥测出口（worker 监听）
   │  bind(14540) ←recvfrom         ←指令入口（地面指令写回串口）
   ▼
[worker.py] --HTTP POST /api/v1/heartbeat--> [master.go :8080]
```

与 Stage 0 的衔接：worker.py 与 master.go 的 HTTP 协议完全复用。真机场景只替换数据来源（SITL → 串口网关），Worker 监听端口仍为 14550，零改动。

## 1. 树莓派串口释放（纯终端）

一键脚本（推荐）：

```bash
# 在树莓派上，把仓库拷过去后执行
cd FANET-Edge-Inference/stage1/scripts
sudo bash setup-serial.sh
sudo reboot
```

等价手工命令（了解每一步在干什么）：

```bash
# 1) 关闭串口控制台（login shell），启用硬件串口
sudo raspi-config nonint do_serial 1

# 2) 禁用蓝牙，释放 PL011 -> /dev/ttyAMA0（树莓派 4/5 默认蓝牙占用 PL011）
echo "dtoverlay=disable-bt" | sudo tee -a /boot/firmware/config.txt
echo "enable_uart=1" | sudo tee -a /boot/firmware/config.txt

# 3) 从 cmdline.txt 移除 console=serial，防止内核控制台抢占串口
sudo sed -i 's/ console=serial0,[0-9]*//; s/ console=ttyAMA0,[0-9]*//' /boot/cmdline.txt

# 4) 重启生效
sudo reboot
```

重启后确认：

```bash
ls -l /dev/ttyAMA0          # 存在
sudo systemctl is-active bluetooth   # inactive（已被禁用）
```

## 2. stty 配置与回环测试

回环测试前提：**拔掉飞控线**，用杜邦线把 GPIO14(TXD) 与 GPIO15(RXD) 短接。

```bash
cd stage1/scripts
bash serial-test.sh                 # 默认 /dev/ttyAMA0 @ 57600
# 输出 PASS: loopback OK 即通信链路正常
```

等价手工命令：

```bash
# 8N1 / 57600 / 非规范模式 / 无回显
stty -F /dev/ttyAMA0 57600 cs8 -cstopb -parenb -icanon -echo min 0 time 5

# 写一个标记，读回校验
echo "FANET-LOOPBACK-1" > /dev/ttyAMA0
timeout 2 head -c 64 /dev/ttyAMA0
```

接上飞控后的快速验证（不再短接）：应看到 MAVLink2 帧头 `0xFD`：

```bash
timeout 3 cat /dev/ttyAMA0 | xxd | head -5
# 期望: fd 00 00 00 ...（MAVLink2 起始字节）
```

## 3. C 网关（二合一，替代 mavlink-router）

```bash
cd stage1/c
gcc -O2 -o gateway gateway.c
# 串口需要权限：当前用户加入 dialout 组后重登，或直接 sudo
sudo ./gateway serial                # Stage 1 真机串口桥，默认 /dev/ttyAMA0
# 日志: [gw] serial /dev/ttyAMA0 open @57600
./gateway udp                        # Stage 0 仿真也可用: 14540 -> 14550 纯转发
```

`gateway.c` 是 `mavlink_serial_gateway.c` 与 `udp_gateway.c` 的二合一（子命令选择模式），
部署只编译一个文件。旧的两个程序仍保留可用。当前实现的非阻塞与可靠性细节：

- 串口写方向采用 64 KiB 环形队列 + `poll(POLLOUT)` 非阻塞写出，替代旧的 `usleep` 自旋重试，
  弱网或串口拥塞时不会卡住上行遥测读取；断链期间未发出的旧指令在重连时直接丢弃，防过期指令回放。
- 每轮 `poll` 有界排空串口与 UDP 输入（`MSG_DONTWAIT`），兼顾突发吞吐与双向公平。
- 断线指数退避 1s→2s→…→30s 叠加 0~25% 随机抖动，避免多机同时上电同步重连碰撞；
  重开串口时自动 `tcflush` 清空残留字节；`SIGINT`/`SIGTERM` 优雅关闭退出。

端口约定：

- UDP **14550**：遥测出口（网关 sendto 到 `--telemetry`，worker 用 `udpin:` 监听，与 Stage 0 一致）
- UDP **14540**：指令入口（网关 bind，地面指令 → 写回串口 → 飞控）

**指令入口安全（默认只允许本机）**：14540 收到的字节会原样写进飞控串口，等于谁发包谁控机。
网关因此默认 `--bind 127.0.0.1`，并在 `recvfrom` 取回源地址做白名单校验，
非白名单来源直接丢弃并限流打日志（`[gw] cmd rejected from ...`）。
旧版 `mavlink_serial_gateway.c` 曾 bind `0.0.0.0` 且不校验来源，同网段任何主机都能向飞控注入 MAVLink 指令；
两个网关现已统一为「默认回环 + 源地址校验」。

需要跨机控飞时显式放行：

```bash
./gateway serial --bind 0.0.0.0 --allow 192.168.1.20   # 地面站 IP 加入白名单，--allow 可重复
```

断线重连已内置：飞控断电/串口异常时程序不退出，指数退避 1s→2s→…→30s
循环重开，退避期间保持 UDP 指令可收（非阻塞）。

## 4. Go Master 真机适配版

```bash
cd stage1/go
go build -o master .
./master                       # 可选 --no-color
```

相对 Stage 0 的变化：

- 基于经过时间计算 `miss_count`（`elapsed / 1s`），超过 3s 无心跳判离线；
  不会因 ticker 相位或 1.0~1.9s 心跳抖动把计数清零而漏判
- 指数退避：离线节点的探测日志按 1s→2s→4s→…→60s 退避，不刷屏；离线超过 10 分钟自动从节点表清理
- 接口防护与兼容：`GET /api/v1/nodes` 统一返回 `{"nodes":[...]}`（与 Stage 0 一致），
  限制单包最大 64 KiB、限制最多 1024 个节点、配置 HTTP Read/Write/Idle 超时；`-addr` 可改监听地址
- ANSI 彩色日志：绿=上线，红=离线，黄=退避探测
- `/metrics`：Prometheus 文本格式指标（label 按 Prometheus 规范转义），Grafana 直接抓

Prometheus 抓取配置（prometheus.yml）：

```yaml
scrape_configs:
  - job_name: fanet
    static_configs:
      - targets: ["<地面站IP>:8080"]
```

```bash
curl http://127.0.0.1:8080/metrics   # 手动验证: fanet_nodes_online / fanet_node_miss_count{id=...}
```

## 5. Worker 复用（HTTP 接口不变，默认行为更安全）

```bash
cd ../stage0/python
python3 worker.py              # 端点和 Master 地址都不变
```

本地优化后的 worker 变化：

- **低电量默认只告警不返航**：显式加 `--enable-rtl` 才会下发 RTL；带 `COMMAND_ACK` 确认、
  3s 未确认最多重发 2 次、60s 冷却与电量恢复迟滞（回到阈值+5% 才解锁），防止阈值抖动反复返航。
- **弱网上报不卡采集**：心跳改由后台守护线程经持久 HTTP 长连接发送（队列满丢旧保新），
  HTTP 超时/失败不会阻塞 MAVLink 采集循环导致超时误判离线。
- **断流自愈与防陈旧**：等待飞控心跳带 10s 超时自动重试；某类消息超过 `--stale-after`（默认 5s）
  未更新时对应字段置 `None` 并附 `telemetry_age_ms`，不拿旧坐标冒充实时位置。
- **多机防混流**：默认只处理握手飞控 `target_system` 的消息（或 `--target-system` 指定 sysid），
  JSON 带 `sys_id`。多机请为每架各起一个 worker（不同监听端口 / `mavlink-router` 分流、不同 `--node-id`）。

## 6. 真实弱网测试（上下行不对称）

支持位置参数与环境变量两种方式（环境变量优先级更高）：

```bash
cd stage1/netem
sudo bash asymmetric-test.sh start eth0 20 200ms        # 网卡 / 丢包20% / 上行延迟200ms
sudo bash asymmetric-test.sh start bat0 30 200ms 5ms    # 再加 5ms 抖动（第4参数 delay，第5参数 jitter）
sudo LOSS=5 DELAY=100ms bash asymmetric-test.sh start eth0   # 环境变量写法仍可用
sudo PORT=14550 bash asymmetric-test.sh start eth0       # 可指定目标 UDP 端口（默认 14550）
sudo bash asymmetric-test.sh stop                        # 清理全部规则
```

延迟与抖动传纯数字（如 `200`）会自动补 `ms` 单位。参数先校验合法性再动网卡配置；
`start` 中途任一步失败会自动回滚已添加的规则，`stop` 幂等清理。

原理与防误伤设计：

- 上行（egress `$IFACE`）：prio + u32 filter 只把目的端口 `$PORT` 的 UDP 分到 netem 延迟/抖动队列，
  其它流量直通 `1:2`（`priomap` 统一指向 band 索引 1）。
- 下行（ingress → ifb0）：**丢包只施加在匹配 `$PORT`（源或目的端口）的 UDP 上**，
  其余下行流量直通 `20:2`——不会再把 SSH(22)、HTTP(8080) 的下行包一起丢掉导致远程断连。
- 不叠加 iptables 随机丢包（早期版本两处各 20% 叠加成 36%，失真；`stop` 仍兼容清理旧 iptables 规则）。

## 7. 联调验证清单

```bash
# 1) 串口有 MAVLink 字节流（见第 2 节 xxd 验证）
# 2) 网关日志无报错，worker 每秒打印 JSON 且 master 返回 {"status":"ok"}
# 3) 节点状态
curl http://127.0.0.1:8080/api/v1/nodes
# 4) 断电测试：拔掉飞控供电，观察网关指数退避重连 + master 红字 OFFLINE
#    恢复供电后自动重新上线（绿字）
# 5) 弱网测试：asymmetric-test.sh start 后，worker 心跳偶发失败属正常，master 不应误判离线
```

## 8. 真机注意

- PX4 TELEM1 默认波特率 57600；ArduPilot 常见 57600/115200，按固件参数设
- 飞控 TX → 树莓派 RX(GPIO15)，飞控 RX → 树莓派 TX(GPIO14)，**必须共地**
- 树莓派 GPIO 是 3.3V TTL，接飞控 TELEM 口前确认电平兼容；长线用 5V 安全电平转换
- 上电顺序：先飞控后树莓派，避免串口电平竞争
- 机载 4G/Wi-Fi 回传时，master 跑在地面站机器，worker 上报地址改成地面站 IP
