# FANET-Edge-Inference 统一构建入口
#
# 用法（在 WSL / Linux / 树莓派上）：
#   make            编译全部 C 目标到 build/
#   make c          只编译 C
#   make go         编译三个 Go 模块（需本地有 go）
#   make py         Python 语法自检（不安装任何第三方包）
#   make check      一条命令完成 stage0 构建 + 自检
#   make clean      清理 build/
#
# 说明：
#   - 本 Makefile 只负责"编译与自检"，不改动任何运行时配置。
#   - Windows 上默认没有 gcc：在 WSL 里执行 `make`，或直接用
#     scripts/stage0-check.ps1（它会调用 WSL 的 gcc，并在 Windows 侧编译 Go）。

CC      ?= gcc
CFLAGS  ?= -O2 -Wall -Wextra
BUILD   ?= build
GO      ?= go
PYTHON  ?= python3

STAGE0_C := $(BUILD)/stage0/udp_gateway
STAGE1_C := $(BUILD)/stage1/gateway $(BUILD)/stage1/mavlink_serial_gateway

.PHONY: all c go py test test-py test-go check clean help

all: c
	@echo "== C 构建完成: $(STAGE0_C) $(STAGE1_C) =="

# ---------- C ----------

c: $(STAGE0_C) $(STAGE1_C)
	@echo "== C 目标就绪 =="

$(STAGE0_C): stage0/c/udp_gateway.c
	@mkdir -p $(dir $@)
	$(CC) $(CFLAGS) -o $@ $<

$(BUILD)/stage1/gateway: stage1/c/gateway.c
	@mkdir -p $(dir $@)
	$(CC) $(CFLAGS) -o $@ $<

$(BUILD)/stage1/mavlink_serial_gateway: stage1/c/mavlink_serial_gateway.c
	@mkdir -p $(dir $@)
	$(CC) $(CFLAGS) -o $@ $<

# ---------- Go ----------
# 输出到 build/ 下，避免把可执行文件留在源码目录里。

go:
	@command -v $(GO) >/dev/null 2>&1 || { \
		echo "未找到 $(GO)：Go 目标请在已安装 go 的环境执行（Windows 侧 make go，或改用 scripts/stage0-check.ps1）"; \
		exit 1; }
	@mkdir -p $(BUILD)/stage0 $(BUILD)/stage1
	cd stage0/go && $(GO) build -o $(CURDIR)/$(BUILD)/stage0/master .
	cd stage1/go && $(GO) build -o $(CURDIR)/$(BUILD)/stage1/master .
	cd examples/heartbeat && $(GO) build -o $(CURDIR)/$(BUILD)/heartbeat .
	@echo "== Go 目标就绪: $(BUILD)/stage0/master $(BUILD)/stage1/master $(BUILD)/heartbeat =="

# ---------- Python ----------
# 只做字节码编译，验证语法；运行期依赖见 requirements.txt。

py:
	$(PYTHON) -m py_compile stage0/python/worker.py examples/telemetry/telemetry.py
	@echo "== Python 语法检查通过 =="

# ---------- 单元测试 ----------

test-py:
	cd stage0/python && $(PYTHON) -m unittest -v test_worker.py

test-go:
	cd stage0/go && $(GO) test ./...
	cd stage1/go && $(GO) test ./...
	cd examples/heartbeat && $(GO) test ./...

test: test-py test-go

# ---------- 一键自检 ----------

check:
	bash scripts/stage0-check.sh

clean:
	rm -rf $(BUILD)
	rm -rf stage0/python/__pycache__ examples/telemetry/__pycache__
	@echo "== 已清理 $(BUILD)/ 与 Python 缓存 =="

help:
	@echo "make / make c / make go / make py / make test / make test-py / make test-go / make check / make clean"
