/*
 * udp_gateway: 极简 UDP 转发网关（C，零第三方库）。
 *
 * bind 14540 接收 PX4 SITL 发来的 MAVLink 原始字节流，
 * 原封不动转发到 --telemetry 指定的地址（默认 127.0.0.1:14550）。
 *
 * 编译运行:
 *   gcc -O2 -o udp_gateway udp_gateway.c
 *   ./udp_gateway --telemetry 127.0.0.1:14550
 *
 * 可替代 mavlink-router 完成 Stage 0 的转发角色。
 * 协议无状态：不解析 MAVLink 内容，纯字节搬运。
 *
 * 注意（收不到遥测时先查这里）：
 *   本网关只做 sendto，不学习发送方地址，也不自己监听 14550。
 *   因此接收端必须在 --telemetry 端口上处于监听状态，即 worker 用
 *   udpin:0.0.0.0:14550（pymavlink 的服务端模式），而不是 udp:（客户端模式）。
 *   客户端模式的 worker 从不监听端口，网关发出的字节会被内核丢弃。
 */
#include <arpa/inet.h>
#include <netinet/in.h>
#include <stdio.h>
#include <stdlib.h>
#include <string.h>
#include <sys/socket.h>
#include <unistd.h>

#define BUF_SIZE 4096   /* MAVLink 单包远小于此，缓冲区按 MTU 给足 */
#define SRC_PORT 14540  /* 监听 PX4 SITL 的输出端口 */
#define BIND_IP "127.0.0.1" /* 默认只监听本机，跨机抓包需显式 --bind */
#define DST_IP "127.0.0.1"
#define DST_PORT 14550  /* 转发目标（Python worker 监听端口） */

static void usage(const char *prog)
{
    fprintf(stderr,
            "用法: %s [选项]\n"
            "  --bind <ip>            监听地址，默认 " BIND_IP "（仅本机 SITL）\n"
            "  --telemetry <ip:port>  遥测转发目标，默认 " DST_IP ":%d\n"
            "  -h, --help             显示本帮助\n",
            prog, DST_PORT);
}

/* 拆分 "ip:port"，成功返回 0，失败返回 -1。 */
static int parse_hostport(const char *s, char *ip, size_t ip_len, int *port)
{
    const char *colon = strrchr(s, ':');
    if (colon == NULL)
        return -1;

    size_t n = (size_t)(colon - s);
    if (n == 0 || n >= ip_len)
        return -1;
    memcpy(ip, s, n);
    ip[n] = '\0';

    char *end = NULL;
    long p = strtol(colon + 1, &end, 10);
    if (end == colon + 1 || *end != '\0' || p <= 0 || p > 65535)
        return -1;

    *port = (int)p;
    return 0;
}

int main(int argc, char **argv) {
    int fd;
    struct sockaddr_in src_addr, dst_addr;
    char buf[BUF_SIZE];
    const char *bind_ip = BIND_IP;
    char dst_ip[16];
    int dst_port = DST_PORT;

    snprintf(dst_ip, sizeof(dst_ip), "%s", DST_IP);

    /* 参数：默认值与 README 保持一致，命令行可覆盖 */
    for (int i = 1; i < argc; i++) {
        if (strcmp(argv[i], "--bind") == 0 && i + 1 < argc) {
            bind_ip = argv[++i];
        } else if (strcmp(argv[i], "--telemetry") == 0 && i + 1 < argc) {
            const char *val = argv[++i];
            if (parse_hostport(val, dst_ip, sizeof(dst_ip), &dst_port) != 0) {
                fprintf(stderr, "invalid --telemetry: %s (expect ip:port)\n", val);
                return 1;
            }
        } else if (strcmp(argv[i], "-h") == 0 || strcmp(argv[i], "--help") == 0) {
            usage(argv[0]);
            return 0;
        } else {
            fprintf(stderr, "unknown argument: %s\n", argv[i]);
            usage(argv[0]);
            return 1;
        }
    }

    /* 1. socket 初始化：AF_INET + SOCK_DGRAM = UDP */
    fd = socket(AF_INET, SOCK_DGRAM, 0);
    if (fd < 0) {
        perror("socket");
        return 1;
    }

    /* 允许端口快速复用，避免重启时 TIME_WAIT 阻塞 bind */
    int opt = 1;
    if (setsockopt(fd, SOL_SOCKET, SO_REUSEADDR, &opt, sizeof(opt)) < 0) {
        perror("setsockopt");
    }

    /* 2. bind：默认 127.0.0.1 + SRC_PORT（只接本机 SITL，避免外部注入） */
    memset(&src_addr, 0, sizeof(src_addr));
    src_addr.sin_family = AF_INET;
    src_addr.sin_port = htons(SRC_PORT);
    if (inet_pton(AF_INET, bind_ip, &src_addr.sin_addr) != 1) {
        fprintf(stderr, "invalid --bind: %s\n", bind_ip);
        close(fd);
        return 1;
    }

    if (bind(fd, (struct sockaddr *)&src_addr, sizeof(src_addr)) < 0) {
        perror("bind");
        close(fd);
        return 1;
    }

    /* 转发目标地址（用 inet_pton 替换已废弃的 inet_addr，并校验转换结果） */
    memset(&dst_addr, 0, sizeof(dst_addr));
    dst_addr.sin_family = AF_INET;
    if (inet_pton(AF_INET, dst_ip, &dst_addr.sin_addr) != 1) {
        fprintf(stderr, "invalid telemetry ip: %s\n", dst_ip);
        close(fd);
        return 1;
    }
    dst_addr.sin_port = htons((uint16_t)dst_port);

    printf("udp gateway: %s:%d -> %s:%d\n", bind_ip, SRC_PORT, dst_ip, dst_port);
    fflush(stdout);

    /* 3. recvfrom 循环：收到多少转发多少 */
    int logged_peer = 0;
    for (;;) {
        /* 取回源地址：方便定位"到底谁在发"，也避免 NULL,NULL 的隐式行为 */
        struct sockaddr_in peer;
        socklen_t peer_len = sizeof(peer);
        ssize_t n = recvfrom(fd, buf, sizeof(buf), 0,
                             (struct sockaddr *)&peer, &peer_len);
        if (n < 0) {
            perror("recvfrom");
            continue;
        }
        if (!logged_peer) {
            char ip[INET_ADDRSTRLEN];
            inet_ntop(AF_INET, &peer.sin_addr, ip, sizeof(ip));
            printf("udp gateway: first packet from %s:%u\n",
                   ip, (unsigned)ntohs(peer.sin_port));
            fflush(stdout);
            logged_peer = 1;
        }
        if (sendto(fd, buf, (size_t)n, 0,
                   (struct sockaddr *)&dst_addr, sizeof(dst_addr)) < 0) {
            perror("sendto");
        }
    }

    /* 常驻进程：无退出路径，收到信号时由内核回收 socket */
    return 0;
}
