# 06 分阶段验证路线图

总原则：每一阶段都有可验证的验收标准，前序未通过不进下一阶段。

## 阶段 0：本地仿真（纯软件）

目标：跑通「虚拟无人机 → MAVLink → 分布式心跳/遥测」最小闭环。

工具/SDK：

- PX4 SITL + Gazebo（`make px4_sitl gazebo-classic` / `sitl_multiple_run.sh 2` 双机）
- mavlink-router（UDP 汇总）
- MAVSDK-Python 或 pymavlink
- examples/heartbeat（Go UDP 节点发现）
- tc/netem 模拟丢包延迟

验收：

- 双机 SITL 遥测同时进入一个 UDP 端点
- 心跳节点在丢包 10% 下 5 秒内感知成员变化
- 可选：GStreamer 推一路测试流验证 mesh 拓扑下视频通路

## 阶段 1：单台真机 + 外挂树莓派

目标：真机遥测稳定接入，数据进入分布式框架。

工具/SDK：

- PX4 / ArduPilot 开放飞控（Holybro Pixhawk 系列等）。大疆 Mini 5 Pro 飞控封闭，仅作编队视觉/载荷平台，不参与本项目机载链路
- 树莓派 4B/5：UART 接飞控 TELEM1（57600）
- mavlink-router + pymavlink / MAVSDK-Python
- 4G HAT（EC20/SIM7600）回传地面站

验收：

- 1 小时连续飞行遥测无断流（UART 层无丢帧）
- 姿态/GPS 进入 Go 服务并可被查询
- 4G 回传通路打通，地面站看到实时位置

## 阶段 2：地面双机 Mesh

目标：两节点自组网互通，视频/张量 P2P。

工具/SDK：

- batman-adv（或 802.11s）双 USB Wi-Fi 网卡
- memberlist 心跳 + 节点角色元数据
- GStreamer RTSP / Pion WebRTC 视频互推
- tc/netem 在 mesh 接口上压测

验收：

- 两节点 bat0 互通，Ping 稳定
- 断电一个节点，另一个 3 秒内感知
- 视频流跨 mesh 传输 1080p @ 20fps 无明显卡顿（或明确记录瓶颈参数）

## 阶段 3：空中双机/多机集群

目标：真实空中集群 + 边缘推理验证。

工具/SDK：

- PX4 / ArduPilot 开放飞控双机 + 树莓派节点
- batman-adv mesh + LoRa 带外控制（可选）
- k3s 机载编排，llama.cpp / exo 跑量化小模型
- 4G 回传地面站监控

验收：

- 双机空中编队遥测互见，mesh 链路持续 30 分钟以上
- 机载推理：单节点跑通 Q4 小模型；双节点 exo 集群完成请求分发
- 断链恢复（mesh 重建）不丢任务上下文

## 里程碑排期建议（单人业余时间）

| 阶段 | 建议周期 | 关键风险 |
|---|---|---|
| 0 | 2~3 周 | 仿真环境版本兼容（PX4 与 Gazebo 版本） |
| 1 | 3~4 周 | UART 接线/波特率、供电稳定性 |
| 2 | 3~4 周 | Wi-Fi 网卡驱动、mesh 配置 |
| 3 | 4~6 周 | 真机适航/场地、链路干扰 |

## 落地清单（买什么）

- 树莓派 4B/5 ×2（阶段 1 起）
- USB Wi-Fi 网卡（RTL8812AU / MT7612）×2
- LoRa 模块（E32-900T 或 433M 版本）×2（阶段 3 可选）
- 4G HAT（EC20/SIM7600）×2（阶段 1 起）
- 开放飞控板（PX4 兼容，如 Holybro Pixhawk 系列）

## 下一步行动计划（Stage 2 起步）

以下按周拆解执行清单。状态列统一为 **[ ] 待办 / [x] 已完成**；类型列统一为 **硬件依赖**（需实物到位后才能推进）或 **纯软件**（不阻塞进度，可提前做）。
「前置完成」指该项所需能力已在不依赖 Stage 2 硬件的前提下，于本轮仓库修复中提前落地，表中以 `[x]` 标记并在文末列出对应改动。

### 第 1 周：地面双节点链路打通

| # | 任务 | 类型 | 状态 | 验收标准 |
|---|------|------|------|----------|
| 1.1 | 硬件准备：树莓派 4B/5 ×2，配同型号 USB 网卡（RTL8812AU），避免驱动版本不一致导致 mesh 建链失败 | **硬件依赖** | [ ] | — |
| 1.2 | 驱动编译（Raspberry Pi OS Lite Bookworm）：<br>`sudo apt install -y raspberrypi-kernel-headers bc dkms git && cd rtl8812au && sudo make dkms_install` | 硬件依赖<br>(需 1.1 网卡) | [ ] | `iw list \| grep -A8 "Supported interface modes"` 出现 `mesh point` |
| 1.3 | 802.11s 最小原型（先验连通，不求规模）：<br>`sudo iw dev wlan1 interface add mesh0 type mp; sudo iw dev mesh0 mesh join fanet-mesh freq 5180; sudo ip link set mesh0 up; sudo ip addr add 10.10.0.1/24 dev mesh0` | 硬件依赖<br>(需 1.1 网卡) | [ ] | 对端用 10.10.0.2 能 ping 通 |
| 1.4 | batman-adv 多跳路由（Stage 2 主用）：<br>`sudo modprobe batman_adv; sudo batctl if add wlan1; sudo ip link set bat0 up; sudo batctl n && sudo batctl o` | 硬件依赖<br>(需 1.1 网卡) | [ ] | `batctl o` 能看到对端 originator |
| 1.5 | 验收：丢包 0 与邻居表稳定 | 硬件依赖<br>(需 1.1 网卡) | [ ] | `ping -c 100 10.10.0.2` 丢包 0；`iw dev mesh0 station dump` 信号强度稳定 |

### 第 2 周：节点发现与心跳改造

| # | 任务 | 类型 | 状态 | 验收标准 |
|---|------|------|------|----------|
| 2.1 | 用 memberlist（hashicorp）替换 examples/heartbeat 里的 UDP 组播示例，端口 7946 TCP/UDP，绑定 bat0 地址 | 硬件依赖<br>(需 1.4 bat0) | [ ] | master 侧无进程退出现象 |
| 2.2 | 心跳周期 500ms，节点超时判定 3 次未响应即剔除 | 硬件依赖<br>(需 1.4 bat0) | [ ] | 拔掉对端电源后 3s 内成员表移除该节点；重上电 2s 内重新加入 |

### 第 3 周：视频链路

| # | 任务 | 类型 | 状态 | 验收标准 |
|---|------|------|------|----------|
| 3.1 | GStreamer 发送端：v4l2src → x264enc tune=zerolatency bitrate=2000 → rtph264pay → udpsink host=10.10.0.2 port=5600 | 硬件依赖<br>(需 1.4 bat0) | [ ] | 接收端 udpsrc:5600 → rtph264depay → avdec_h264 → autovideosink 正常播放 |
| 3.2 | 视频流跨 mesh 传输 1080p @ 20fps 无明显卡顿（或明确记录瓶颈参数） | 硬件依赖<br>(需 1.4 bat0) | [ ] | 连续播放 20min 不中断，端到端延迟 <300ms（秒表打点法实测） |

### 第 4 周：弱网压测与数据留档（前置条件已由本轮修复补齐）

| # | 任务 | 类型 | 状态 | 验收标准 |
|---|------|------|------|----------|
| 4.1 | 压测脚本参数化能力：`cd stage1/netem && sudo ./asymmetric-test.sh start <iface> <loss%> <delay>`，支持任意接口名、丢包率、抖动参数 | 纯软件 | [x] | 脚本不再硬编码接口名与丢包率，可被 `LOSS`/`DELAY` 环境变量覆盖 |
| 4.2 | 在 bat0 上实际执行 30% 丢包 / 5ms 抖动压测（`sudo bash asymmetric-test.sh start bat0 30 0ms 5ms` → `stop`，四位置参数依次为 iface / loss% / delay / jitter），复现视频卡顿与心跳误判并记录恢复参数 | 硬件依赖<br>(需 1.4 bat0) | [ ] | 停止丢包后视频与心跳均在 10s 内自行恢复；`stop` 后 `tc qdisc show` 无残留规则 |
| 4.3 | 记录矩阵：丢包率 × 带宽限制下的视频帧率、心跳感知延迟、节点误剔除次数，写入 docs/ 实测表格 | 硬件依赖<br>(需 1.4 bat0) | [ ] | 数据可作为论文实测章节素材，并能支撑 Stage 3 分级推理的取舍论证 |

### Stage 3 前置（可与上面并行）

| # | 任务 | 类型 | 状态 | 备注 |
|---|------|------|------|------|
| S3-1 | 单节点 k3s：`curl -sfL https://get.k3s.io \| sh -`，确认 ARM64 容器可调度 | 硬件依赖<br>(需树莓派) | [ ] | — |
| S3-2 | llama.cpp 树莓派编译 Q4 量化小模型，记录 tokens/s 基线作为分层推理对照 | 硬件依赖<br>(需树莓派) | [ ] | 记录基线供后续对比 |
| S3-3 | exo 双节点手工跑通分组与 tensor 切分，再迁到 k8s | 硬件依赖<br>(需 2 台树莓派) | [ ] | 先在两台机器上手动验证 |

#### 本轮已前置完成的阶段 2 相关能力

- **P0-2 netem 双重丢包修复**（`stage1/netem/asymmetric-test.sh`）：删除 iptables 随机丢包叠加段，下行丢包唯一施加点改为 ifb0 netem，并增加 `LOSS`/`DELAY` 环境变量覆盖能力。该修复使仓库具备正确的弱网压测基准工具，是第 4 周压测与留档工作的前提（对应 4.1 已标记 `[x]`）。
- **`scripts/stage0-check.sh` 新增 P0 回归护栏**：网关不得残留 `recvfrom(..., NULL, NULL)`、netem 不得叠加 iptables 丢包，防止后续开发回退到不安全写法。
- **统一构建入口 `Makefile`**：`make check` 一条命令覆盖 C 目标编译零告警、Python 语法检查与上述回归护栏，为第 1 周的驱动/mesh 验证提供可复用的本机自检基线。
- **GitHub Actions CI（`.github/workflows/ci.yml`）**：push / pull_request 到 main 时在 ubuntu-latest 上完成 gcc + go + python3 全链路构建与 `make check`。Stage 2 起任何 mesh / 心跳 / 视频改造提交都会先过这道自动门禁，避免在只有树莓派可验的环境下引入低层回归。
- **Go 模块版本统一（全部 `go 1.22`）**：`stage1/go/go.mod` 由 `1.21` 升至 `1.22`，与 stage0 / examples 对齐，使第 2 周引入 memberlist（要求较新 Go 与 modules 语义）时不存在跨模块版本分裂风险。
