/*
 * gateway.c — 二合一 MAVLink 网关（C，零第三方依赖）。
 *
 * 一个二进制替代两个程序：
 *   - udp 模式    = Stage 0：14540 -> --telemetry 纯转发（校验来源白名单）
 *   - serial 模式 = Stage 1：串口 <-> UDP 双向桥
 *
 * 用法:
 *   ./gateway udp                       # Stage 0 仿真转发
 *   ./gateway serial [/dev/ttyAMA0]     # Stage 1 真机串口桥（默认 /dev/ttyAMA0 @57600）
 *
 * 选项（两种模式通用，写在最后）:
 *   --bind <ip>            指令入口监听地址，默认 127.0.0.1
 *   --telemetry <ip:port>  遥测转发目标，默认 127.0.0.1:14550
 *   --allow <ip>           放行一个指令来源 IP，可重复；默认仅 127.0.0.1
 *
 * 指令入口安全（默认最小暴露面）:
 *   14540 收到的字节会被原样写进飞控串口，等价于"谁能发包谁就能控飞机"。
 *   因此默认 bind 127.0.0.1 + recvfrom 源地址白名单校验（非白名单丢包并限流打日志）。
 *   注意：源地址校验不等于加密认证，跨公网/不可信网络请配合 VPN 或链路加密。
 *
 * 可靠性设计（serial 模式）:
 *   - 串口 O_NONBLOCK + poll，写方向采用环形队列 + POLLOUT 非阻塞排空，
 *     不再在单线程循环里 usleep 自旋等待写满（避免阻塞期间丢飞控上行遥测）。
 *   - 每轮 poll 有界排空串口与 UDP 输入，兼顾突发流量与双向公平。
 *   - 串口断开后指数退避重连（1s->...->30s）并叠加随机抖动，避免多机同时重连碰撞；
 *     重连成功时 tcflush 清空残留字节，并丢弃断链期间积压的旧控制指令（防过期指令回放）。
 *   - SIGINT / SIGTERM 优雅退出，关闭串口与 socket。
 *
 * 编译: gcc -O2 -Wall -Wextra -o gateway gateway.c
 */
#include <arpa/inet.h>
#include <errno.h>
#include <fcntl.h>
#include <netinet/in.h>
#include <poll.h>
#include <signal.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <termios.h>
#include <time.h>
#include <unistd.h>

#define SERIAL_DEV      "/dev/ttyAMA0"
#define SERIAL_BAUD     B57600

#define TELEMETRY_PORT  14550   /* 遥测出口：worker 监听 */
#define CMD_PORT        14540   /* 指令入口：地面指令 */

#define BIND_IP         "127.0.0.1" /* 指令入口默认只听本机，跨机需 --bind */
#define TELEMETRY_IP    "127.0.0.1" /* 遥测默认发本机 worker */
#define MAX_ALLOW       8           /* 指令来源白名单槽位上限 */
#define DENY_LOG_EVERY  100         /* 被拒包日志限流：每 N 个打印一次 */

#define BUF_SIZE        4096
#define RECONNECT_MIN   1       /* 重连最小间隔（秒） */
#define RECONNECT_MAX   30      /* 重连最大间隔（秒） */
#define MAX_DRAIN       16      /* 单次 poll 单向最大连续读次数，防止单向打满饿死另一向 */
#define TX_RING_SIZE    65536   /* 下行指令发送环形队列容量（2 的幂） */
#define TX_RING_MASK    (TX_RING_SIZE - 1)

/* ---------- 信号与通用工具 ---------- */

static volatile sig_atomic_t g_stop = 0;

static void on_signal(int sig)
{
    (void)sig;
    g_stop = 1;
}

static void install_signal_handlers(void)
{
    struct sigaction sa;
    memset(&sa, 0, sizeof(sa));
    sa.sa_handler = on_signal;
    sigemptyset(&sa.sa_mask);
    /* 不设 SA_RESTART，让阻塞中的 poll 立即被 EINTR 唤醒退出 */
    sigaction(SIGINT, &sa, NULL);
    sigaction(SIGTERM, &sa, NULL);
}

/* 单调时钟毫秒：用于非阻塞重连调度 */
static long long now_ms(void)
{
    struct timespec ts;
    clock_gettime(CLOCK_MONOTONIC, &ts);
    return (long long)ts.tv_sec * 1000 + ts.tv_nsec / 1000000;
}

/* 指数退避：翻倍并封顶。 */
static unsigned int next_backoff(unsigned int cur)
{
    if (cur * 2 > RECONNECT_MAX)
        return RECONNECT_MAX;
    return cur * 2;
}

/* 带 0~25% 正向抖动的退避等待毫秒数，避免多机同时上电重连同步碰撞。 */
static long long backoff_delay_ms(unsigned int backoff_sec)
{
    long long base = (long long)backoff_sec * 1000;
    return base + (long long)(rand() % (backoff_sec * 250 + 1));
}

/* ---------- 串口（serial 模式） ---------- */

/* 打开串口并配置为 8N1 / 指定波特率 / 非阻塞读写。成功返回 fd，失败返回 -1。 */
static int serial_open(const char *path)
{
    int fd = open(path, O_RDWR | O_NOCTTY | O_NONBLOCK);
    if (fd < 0) {
        perror("serial open");
        return -1;
    }

    struct termios tty;
    if (tcgetattr(fd, &tty) != 0) {
        perror("tcgetattr");
        close(fd);
        return -1;
    }

    cfsetispeed(&tty, SERIAL_BAUD);
    cfsetospeed(&tty, SERIAL_BAUD);
    cfmakeraw(&tty);

    tty.c_cflag |= (CLOCAL | CREAD);
    tty.c_cflag &= ~CSIZE;
    tty.c_cflag |= CS8;
    tty.c_cflag &= ~CSTOPB;
    tty.c_cflag &= ~PARENB;
    tty.c_cflag &= ~CRTSCTS;   /* 不使用硬件流控（部分适配器不支持） */

    tty.c_cc[VMIN] = 0;
    tty.c_cc[VTIME] = 0;

    if (tcsetattr(fd, TCSANOW, &tty) != 0) {
        perror("tcsetattr");
        close(fd);
        return -1;
    }
    /* 清掉打开前驱动缓冲里可能残留的噪声字节 */
    tcflush(fd, TCIOFLUSH);
    return fd;
}

/* 串口下行环形字节队列：poll(POLLOUT) 触发非阻塞写，主循环永不阻塞在串口写上。 */
typedef struct {
    unsigned char data[TX_RING_SIZE];
    size_t head;   /* 下一个写入位置 */
    size_t tail;   /* 下一个读取位置 */
    size_t len;    /* 当前字节数 */
} tx_ring_t;

static void tx_init(tx_ring_t *q)
{
    memset(q, 0, sizeof(*q));
}

/* 入队一个完整 UDP 数据报；空间不足则整包丢弃（不截断半包指令），返回 0 表示已入队。 */
static int tx_push(tx_ring_t *q, const char *buf, size_t n)
{
    if (n == 0 || n > TX_RING_SIZE - q->len)
        return -1;
    for (size_t i = 0; i < n; i++) {
        q->data[q->head] = (unsigned char)buf[i];
        q->head = (q->head + 1) & TX_RING_MASK;
    }
    q->len += n;
    return 0;
}

/* 非阻塞排空发送队列；返回 0 正常，返回 -1 表示串口发生致命写错误应重连。 */
static int tx_flush_nonblock(int fd, tx_ring_t *q)
{
    while (q->len > 0) {
        size_t chunk = (q->head >= q->tail)
            ? (q->len) : (TX_RING_SIZE - q->tail);
        if (chunk > q->len)
            chunk = q->len;
        ssize_t w = write(fd, q->data + q->tail, chunk);
        if (w > 0) {
            q->tail = (q->tail + (size_t)w) & TX_RING_MASK;
            q->len -= (size_t)w;
            continue;
        }
        if (w < 0 && (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR))
            return 0;   /* 内核缓冲已满，下轮 POLLOUT 继续写 */
        perror("serial write");
        return -1;
    }
    return 0;
}

/* ---------- 指令入口配置（main 解析，两种模式共用） ---------- */

static struct sockaddr_in g_tele;         /* 遥测出口目标（含 family/ip/port） */
static struct in_addr g_allow[MAX_ALLOW]; /* 指令来源白名单 */
static int g_allow_count = 0;
static unsigned long g_denied = 0;        /* 被拒包累计，用于日志限流 */

/* 解析 "ip:port" 写入 sockaddr_in，成功返回 0 */
static int parse_hostport(const char *s, struct sockaddr_in *out)
{
    const char *colon = strrchr(s, ':');
    char ip[16];
    if (colon == NULL)
        return -1;

    size_t n = (size_t)(colon - s);
    if (n == 0 || n >= sizeof(ip))
        return -1;
    memcpy(ip, s, n);
    ip[n] = '\0';

    char *end = NULL;
    long p = strtol(colon + 1, &end, 10);
    if (end == colon + 1 || *end != '\0' || p <= 0 || p > 65535)
        return -1;

    memset(out, 0, sizeof(*out));
    out->sin_family = AF_INET;
    if (inet_pton(AF_INET, ip, &out->sin_addr) != 1)
        return -1;
    out->sin_port = htons((uint16_t)p);
    return 0;
}

/* 把一个来源 IP 加入白名单，成功返回 0 */
static int allow_add(const char *ip)
{
    if (g_allow_count >= MAX_ALLOW) {
        fprintf(stderr, "白名单已满(%d)，忽略: %s\n", MAX_ALLOW, ip);
        return -1;
    }
    if (inet_pton(AF_INET, ip, &g_allow[g_allow_count]) != 1) {
        fprintf(stderr, "非法 --allow: %s\n", ip);
        return -1;
    }
    g_allow_count++;
    return 0;
}

/* 来源是否可信：不可信直接丢包，日志限流防刷屏 */
static int cmd_source_allowed(const struct sockaddr_in *src)
{
    for (int i = 0; i < g_allow_count; i++) {
        if (g_allow[i].s_addr == src->sin_addr.s_addr)
            return 1;
    }
    g_denied++;
    if (g_denied <= 5 || g_denied % DENY_LOG_EVERY == 0) {
        char ip[INET_ADDRSTRLEN];
        inet_ntop(AF_INET, &src->sin_addr, ip, sizeof(ip));
        printf("[gw] cmd rejected from %s:%u (not allowed, total %lu)\n",
               ip, (unsigned)ntohs(src->sin_port), g_denied);
        fflush(stdout);
    }
    return 0;
}

/* ---------- UDP ---------- */

/* 创建 UDP server 并 bind 到 ip:port（指令入口）。
 * ip 默认 127.0.0.1，只有跨机场景才由 --bind 显式放开。 */
static int udp_server_init(const char *ip, int port)
{
    int fd = socket(AF_INET, SOCK_DGRAM, 0);
    if (fd < 0) {
        perror("socket");
        return -1;
    }
    int opt = 1;
    if (setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt)) < 0) {
        perror("setsockopt");
    }

    struct sockaddr_in addr;
    memset(&addr, 0, sizeof(addr));
    addr.sin_family = AF_INET;
    addr.sin_port = htons((uint16_t)port);

    if (inet_pton(AF_INET, ip, &addr.sin_addr) != 1) {
        fprintf(stderr, "非法 bind 地址: %s\n", ip);
        close(fd);
        return -1;
    }

    if (bind(fd, (struct sockaddr *)&addr, sizeof(addr)) < 0) {
        perror("bind");
        close(fd);
        return -1;
    }

    printf("[gw] cmd inlet bound on %s:%d, allow %d host(s)\n",
           ip, port, g_allow_count);
    fflush(stdout);
    return fd;
}

/* ---------- 模式 1：纯 UDP 转发（Stage 0 SITL） ---------- */

static int run_udp_mode(const char *bind_ip)
{
    int fd = udp_server_init(bind_ip, CMD_PORT);
    if (fd < 0)
        return 1;

    char tele[INET_ADDRSTRLEN];
    inet_ntop(AF_INET, &g_tele.sin_addr, tele, sizeof(tele));
    printf("gateway udp: %s:%d -> %s:%d\n", bind_ip, CMD_PORT, tele,
           (int)ntohs(g_tele.sin_port));
    fflush(stdout);

    char buf[BUF_SIZE];
    while (!g_stop) {
        struct pollfd pfd = {.fd = fd, .events = POLLIN, .revents = 0};
        int pr = poll(&pfd, 1, 500);
        if (pr < 0) {
            if (errno == EINTR)
                continue;
            perror("poll");
            break;
        }
        if (pr == 0)
            continue;

        for (int i = 0; i < MAX_DRAIN; i++) {
            struct sockaddr_in src;
            socklen_t src_len = sizeof(src);
            ssize_t n = recvfrom(fd, buf, sizeof(buf), MSG_DONTWAIT,
                                 (struct sockaddr *)&src, &src_len);
            if (n < 0) {
                if (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR)
                    perror("recvfrom");
                break;
            }
            if (n == 0 || !cmd_source_allowed(&src))
                continue;
            if (sendto(fd, buf, (size_t)n, 0,
                       (struct sockaddr *)&g_tele, sizeof(g_tele)) < 0) {
                perror("sendto");
            }
        }
    }
    close(fd);
    return 0;
}

/* ---------- 模式 2：串口 + UDP 双向桥（Stage 1 真机） ---------- */

static int run_serial_mode(const char *dev, const char *bind_ip)
{
    int udp_cmd = udp_server_init(bind_ip, CMD_PORT);
    if (udp_cmd < 0)
        return 1;

    int udp_tele = socket(AF_INET, SOCK_DGRAM, 0);
    if (udp_tele < 0) {
        perror("socket telemetry");
        close(udp_cmd);
        return 1;
    }

    struct sockaddr_in tele_dst = g_tele;
    tx_ring_t txq;
    tx_init(&txq);

    unsigned int backoff = RECONNECT_MIN;
    int serial = -1;
    long long next_reconnect = 0;   /* 串口断开后下次重连时间戳(ms)，期间不阻塞 */

    srand((unsigned int)(time(NULL) ^ getpid()));

    while (!g_stop) {
        struct pollfd fds[2];
        fds[0].fd = serial;
        fds[0].events = (serial >= 0) ? POLLIN : 0;
        if (serial >= 0 && txq.len > 0)
            fds[0].events |= POLLOUT;
        fds[0].revents = 0;
        fds[1].fd = udp_cmd;
        fds[1].events = POLLIN;
        fds[1].revents = 0;

        int timeout = 100;
        if (serial < 0) {
            long long diff = next_reconnect - now_ms();
            if (diff <= 0)
                timeout = 0;
            else if (diff < timeout)
                timeout = (int)diff;
        }

        int pr = poll(fds, 2, timeout);
        if (pr < 0) {
            if (errno == EINTR)
                continue;
            perror("poll");
            break;
        }

        if (serial >= 0) {
            /* 1) 先读飞控上行（即使同时置位 POLLHUP 也能读走最后一帧） */
            for (int r = 0; r < MAX_DRAIN; r++) {
                char buf[BUF_SIZE];
                ssize_t n = read(serial, buf, sizeof(buf));
                if (n > 0) {
                    if (sendto(udp_tele, buf, (size_t)n, 0,
                               (struct sockaddr *)&tele_dst, sizeof(tele_dst)) < 0) {
                        perror("sendto telemetry");
                    }
                    continue;
                }
                if (n == 0)
                    break;  /* O_NONBLOCK 下一般不会出现，防御性退出 */
                if (errno == EAGAIN || errno == EWOULDBLOCK || errno == EINTR)
                    break;
                perror("serial read");
                close(serial);
                serial = -1;
                tx_init(&txq);  /* 丢弃断链期间未发完的旧指令 */
                backoff = next_backoff(backoff);
                long long delay_ms = backoff_delay_ms(backoff);
                next_reconnect = now_ms() + delay_ms;
                printf("[gw] serial lost, retry in %.2fs (UDP still alive)\n",
                       delay_ms / 1000.0);
                break;
            }

            /* 2) 非阻塞写地面下行指令队列 */
            if (serial >= 0 && (fds[0].revents & POLLOUT)) {
                if (tx_flush_nonblock(serial, &txq) < 0) {
                    close(serial);
                    serial = -1;
                    tx_init(&txq);
                    backoff = next_backoff(backoff);
                    next_reconnect = now_ms() + backoff_delay_ms(backoff);
                    printf("[gw] serial write failed, reconnecting\n");
                }
            }

            /* 3) 串口设备失效（HUP/ERR/NVAL）：处理完 POLLIN 后关闭重连 */
            if (serial >= 0 && (fds[0].revents & (POLLERR | POLLHUP | POLLNVAL))) {
                printf("[gw] serial error (revents=0x%x), scheduling reconnect\n",
                       fds[0].revents);
                close(serial);
                serial = -1;
                tx_init(&txq);
                backoff = next_backoff(backoff);
                next_reconnect = now_ms() + backoff_delay_ms(backoff);
            }
        }

        /* 地面 -> 飞控：UDP 14540 收到的合法指令入队，非阻塞由 POLLOUT 写出 */
        if (fds[1].revents & POLLIN) {
            char buf[BUF_SIZE];
            for (int i = 0; i < MAX_DRAIN; i++) {
                struct sockaddr_in src;
                socklen_t src_len = sizeof(src);
                ssize_t n = recvfrom(udp_cmd, buf, sizeof(buf), MSG_DONTWAIT,
                                     (struct sockaddr *)&src, &src_len);
                if (n < 0) {
                    if (errno != EAGAIN && errno != EWOULDBLOCK && errno != EINTR)
                        perror("recvfrom");
                    break;
                }
                if (n <= 0 || !cmd_source_allowed(&src))
                    continue;
                if (serial < 0) {
                    printf("[gw] cmd dropped (%zd bytes), serial down\n", n);
                } else if (tx_push(&txq, buf, (size_t)n) != 0) {
                    static unsigned long qfull = 0;
                    if (++qfull <= 5 || qfull % 100 == 0)
                        printf("[gw] tx queue full, dropped cmd (%zu bytes, total %lu)\n",
                               (size_t)n, qfull);
                }
            }
            /* 若队列已有数据但本轮 POLLOUT 未触发（例如新入队），立即尝试非阻塞排空 */
            if (serial >= 0 && txq.len > 0) {
                if (tx_flush_nonblock(serial, &txq) < 0) {
                    close(serial);
                    serial = -1;
                    tx_init(&txq);
                    backoff = next_backoff(backoff);
                    next_reconnect = now_ms() + backoff_delay_ms(backoff);
                }
            }
        }

        /* 非阻塞重连：到点尝试重开 */
        if (serial < 0 && now_ms() >= next_reconnect) {
            serial = serial_open(dev);
            if (serial >= 0) {
                tx_init(&txq);
                backoff = RECONNECT_MIN;
                printf("[gw] serial %s open @57600, streaming -> udp %d\n",
                       dev, TELEMETRY_PORT);
            } else {
                backoff = next_backoff(backoff);
                long long delay_ms = backoff_delay_ms(backoff);
                next_reconnect = now_ms() + delay_ms;
                printf("[gw] open failed, retry in %.2fs\n", delay_ms / 1000.0);
            }
        }
    }

    printf("[gw] shutting down\n");
    if (serial >= 0)
        close(serial);
    close(udp_tele);
    close(udp_cmd);
    return 0;
}

/* ---------- 入口 ---------- */

static void usage(const char *prog)
{
    fprintf(stderr,
            "用法: %s {udp|serial} [serial-device] [选项]\n"
            "  --bind <ip>            指令入口监听地址，默认 " BIND_IP "\n"
            "  --telemetry <ip:port>  遥测转发目标，默认 " TELEMETRY_IP ":%d\n"
            "  --allow <ip>           放行一个指令来源 IP，可重复；默认仅 127.0.0.1\n"
            "  -h, --help             显示本帮助\n"
            "\n"
            "例: %s serial /dev/ttyAMA0 --bind 0.0.0.0 --allow 192.168.1.20\n",
            prog, TELEMETRY_PORT, prog);
}

int main(int argc, char **argv)
{
    const char *dev = SERIAL_DEV;
    const char *bind_ip = BIND_IP;
    int start = 2;

    if (argc < 2) {
        usage(argv[0]);
        return 1;
    }
    if (strcmp(argv[1], "-h") == 0 || strcmp(argv[1], "--help") == 0) {
        usage(argv[0]);
        return 0;
    }
    if (strcmp(argv[1], "udp") != 0 && strcmp(argv[1], "serial") != 0) {
        fprintf(stderr, "未知模式: %s (可用 udp | serial)\n", argv[1]);
        usage(argv[0]);
        return 1;
    }

    memset(&g_tele, 0, sizeof(g_tele));
    g_tele.sin_family = AF_INET;
    g_tele.sin_port = htons(TELEMETRY_PORT);
    if (inet_pton(AF_INET, TELEMETRY_IP, &g_tele.sin_addr) != 1) {
        fprintf(stderr, "默认遥测地址不可用: %s\n", TELEMETRY_IP);
        return 1;
    }
    allow_add("127.0.0.1");

    if (strcmp(argv[1], "serial") == 0 && argc > 2 && argv[2][0] != '-') {
        dev = argv[2];
        start = 3;
    }

    for (int i = start; i < argc; i++) {
        if (strcmp(argv[i], "--bind") == 0 && i + 1 < argc) {
            bind_ip = argv[++i];
        } else if (strcmp(argv[i], "--telemetry") == 0 && i + 1 < argc) {
            if (parse_hostport(argv[++i], &g_tele) != 0) {
                fprintf(stderr, "非法 --telemetry: %s (需 ip:port)\n", argv[i]);
                return 1;
            }
        } else if (strcmp(argv[i], "--allow") == 0 && i + 1 < argc) {
            if (allow_add(argv[++i]) != 0)
                return 1;
        } else if (strcmp(argv[i], "-h") == 0 || strcmp(argv[i], "--help") == 0) {
            usage(argv[0]);
            return 0;
        } else {
            fprintf(stderr, "未知选项: %s\n", argv[i]);
            usage(argv[0]);
            return 1;
        }
    }

    install_signal_handlers();
    if (strcmp(argv[1], "udp") == 0)
        return run_udp_mode(bind_ip);
    return run_serial_mode(dev, bind_ip);
}
