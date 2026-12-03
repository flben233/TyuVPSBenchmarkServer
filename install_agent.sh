#!/bin/bash

# Lolicon 探针一键安装/更新/卸载脚本
# 项目地址: https://github.com/flben233/TyuVPSBenchmarkServer
# 用法: install_agent.sh [install|update|uninstall] (默认安装)

set -e

# 检测操作系统和架构
OS=$(uname -s | tr '[:upper:]' '[:lower:]')
ARCH=$(uname -m)

case $ARCH in
  x86_64)
    BINARY_ARCH="amd64"
    ;;
  aarch64|arm64)
    BINARY_ARCH="arm64"
    ;;
  loongarch64)
    BINARY_ARCH="loong64"
    ;;
  mips64*)
    BINARY_ARCH="mips64le"
    ;;
  *)
    echo "错误: 不支持的架构: $ARCH"
    exit 1
    ;;
esac

if [ "$OS" != "linux" ] && [ "$OS" != "darwin" ]; then
    echo "错误: 不支持的操作系统: $OS"
    exit 1
fi

INSTALL_DIR="/usr/local/bin"
BINARY_NAME="lolicon-monitor-agent"
SERVICE_NAME="lolicon-monitor-agent.service"
SERVICE_PATH="/etc/systemd/system/$SERVICE_NAME"
FULL_BINARY_NAME="lolicon-monitor-agent-$OS-$BINARY_ARCH"
REPO="flben233/TyuVPSBenchmarkServer"

# 获取指定GitHub仓库最新release的tag名
fetch_latest_tag() {
    curl -s "https://api.github.com/repos/$1/releases/latest" | grep -oP '"tag_name": "\K[^"]+'
}

# 下载最新版探针二进制到指定路径（先下载到临时文件再替换，install/update 共用）
download_latest_binary() {
    local target="$1"
    echo "正在从 GitHub 获取最新版本信息..."
    LATEST_TAG=$(fetch_latest_tag "$REPO")

    if [ -z "$LATEST_TAG" ]; then
      echo "错误: 无法获取最新版本号，请检查网络连接。"
      exit 1
    fi

    local download_url="https://github.com/$REPO/releases/download/$LATEST_TAG/$FULL_BINARY_NAME"
    local tmp_file="${target}.tmp.$$"
    local rc=0
    curl -L -o "$tmp_file" "$download_url" || rc=$?
    if [ "$rc" -ne 0 ]; then
        rm -f "$tmp_file" || true
        echo "错误: 探针二进制文件下载失败，请检查网络连接。"
        exit "$rc"
    fi
    mv -f "$tmp_file" "$target"
    chmod +x "$target"
}

# 安装 nexttrace（回程路由追踪依赖，可选；任何失败仅告警，不阻断安装/更新）
# 资产命名已通过 GitHub Releases API 核实（2026-10-01，最新版本 v1.7.3）：
# - v1.6.5 ~ v1.7.2 每个版本同时提供 nexttrace_linux_amd64 / nexttrace-tiny_linux_amd64 / ntr_linux_amd64 三套命名；
# - v1.7.3 起仅保留 ntr_ 前缀（如 ntr_linux_amd64、ntr_linux_arm64、ntr_linux_loong64、ntr_linux_mips64le、ntr_darwin_amd64），
#   版本号位于下载路径（releases/download/<tag>/<asset>）而非文件名内。
# 因此固定使用 ntr_<os>_<arch> 命名；若上游后续再改名，需按最新 Release 资产清单调整。
install_nexttrace() {
    if command -v nexttrace >/dev/null 2>&1; then
        echo "nexttrace 已安装,跳过"
        return 0
    fi

    local nexttrace_arch=""
    case $BINARY_ARCH in
      amd64|arm64|loong64|mips64le) nexttrace_arch="$BINARY_ARCH" ;;
    esac
    if [ -z "$nexttrace_arch" ]; then
        echo "警告: 架构 $BINARY_ARCH 暂无 nexttrace 预编译产物,跳过安装。"
        return 0
    fi

    echo "正在安装回程路由追踪依赖 nexttrace..."
    local nexttrace_tag
    nexttrace_tag=$(fetch_latest_tag "nxtrace/NTrace-core" || true)
    if [ -z "$nexttrace_tag" ]; then
        echo "警告: 无法获取 nexttrace 最新版本号,跳过安装。"
        return 0
    fi

    local nexttrace_url="https://github.com/nxtrace/NTrace-core/releases/download/$nexttrace_tag/ntr_${OS}_${nexttrace_arch}"
    local nexttrace_tmp="$INSTALL_DIR/.nexttrace.tmp.$$"
    if curl -sL -f -o "$nexttrace_tmp" "$nexttrace_url" \
        && chmod +x "$nexttrace_tmp" \
        && mv -f "$nexttrace_tmp" "$INSTALL_DIR/nexttrace"; then
        echo "nexttrace 安装完成: $INSTALL_DIR/nexttrace"
    else
        rm -f "$nexttrace_tmp" || true
        echo "警告: nexttrace 下载失败,跳过 (回程路由功能需要手动安装 nexttrace)。"
    fi
    return 0
}

# 卸载逻辑
if [ "$1" = "uninstall" ]; then
    echo "--- Lolicon 探针卸载程序 ---"
    if [ "$OS" = "linux" ]; then
        if [ "$EUID" -ne 0 ]; then
            echo "错误: 请以 root 权限运行卸载程序。"
            exit 1
        fi
        echo "正在停止并禁用服务..."
        systemctl stop lolicon-monitor-agent || true
        systemctl disable lolicon-monitor-agent || true
        echo "正在删除 systemd 服务文件..."
        rm -f "/etc/systemd/system/$SERVICE_NAME"
        systemctl daemon-reload
    fi
    echo "正在删除二进制文件..."
    rm -f "$INSTALL_DIR/$BINARY_NAME"
    echo "--- 卸载完成 ---"
    exit 0
fi

# 更新逻辑
if [ "$1" = "update" ]; then
    echo "--- Lolicon 探针更新程序 ---"
    echo "检测到系统架构: $OS-$BINARY_ARCH"

    if [ ! -f "$INSTALL_DIR/$BINARY_NAME" ]; then
        echo "错误: 未找到已安装的探针 ($INSTALL_DIR/$BINARY_NAME)，请先运行安装: sudo $0"
        exit 1
    fi

    if [ "$OS" = "linux" ]; then
        if [ "$EUID" -ne 0 ]; then
            echo "错误: 请以 root 权限运行更新程序。"
            exit 1
        fi
        if [ ! -f "$SERVICE_PATH" ]; then
            echo "错误: 未找到 systemd 服务文件 ($SERVICE_PATH)，请先运行安装: sudo $0"
            exit 1
        fi

        # 从已有 systemd 服务文件中读取现有配置，无需重新输入
        echo "正在从 systemd 服务文件读取现有配置..."
        INSPECTOR_HOST_ID=$(grep -oP 'Environment="INSPECTOR_HOST_ID=\K[^"]*' "$SERVICE_PATH" || true)
        if [ -z "$INSPECTOR_HOST_ID" ]; then
            echo "错误: 无法从服务文件中读取 INSPECTOR_HOST_ID，请卸载后重新安装。"
            exit 1
        fi
        INSPECTOR_SERVER_URL=$(grep -oP 'Environment="INSPECTOR_SERVER_URL=\K[^"]*' "$SERVICE_PATH" || true)
        INSPECTOR_NETWORK_IFACE=$(grep -oP 'Environment="INSPECTOR_NETWORK_IFACE=\K[^"]*' "$SERVICE_PATH" || true)
        echo "已读取现有配置:"
        echo "  INSPECTOR_HOST_ID: $INSPECTOR_HOST_ID"
        echo "  INSPECTOR_SERVER_URL: $INSPECTOR_SERVER_URL"
        echo "  INSPECTOR_NETWORK_IFACE: $INSPECTOR_NETWORK_IFACE"
    fi

    # macOS 无 root 校验，下载前先确认安装目录可写
    if [ "$OS" = "darwin" ] && [ ! -w "$INSTALL_DIR" ]; then
        echo "错误: 无写入权限，请使用 sudo 运行更新。"
        exit 1
    fi

    download_latest_binary "$INSTALL_DIR/$BINARY_NAME"

    install_nexttrace

    if [ "$OS" = "linux" ]; then
        echo "正在重启服务..."
        systemctl daemon-reload
        systemctl restart "$SERVICE_NAME"

        echo ""
        echo "--- 更新完成 ---"
        echo "服务状态: systemctl status lolicon-monitor-agent"
        echo "查看日志: journalctl -u lolicon-monitor-agent -f"
    else
        echo ""
        echo "--- 更新完成 ---"
        echo "提示: 本脚本暂不支持在 macOS 上自动管理服务，请手动重启探针进程以应用新版本。"
        echo "如需卸载，请运行: rm $INSTALL_DIR/$BINARY_NAME"
    fi
    exit 0
fi

# Linux 环境下检查 root 权限（安装 systemd 服务需要）
if [ "$OS" = "linux" ] && [ "$EUID" -ne 0 ]; then
  echo "错误: 请以 root 权限运行安装程序。"
  exit 1
fi

echo "--- Lolicon 探针安装程序 ---"
echo "检测到系统架构: $OS-$BINARY_ARCH"

# 显示可用的网络接口
echo ""
echo "当前可用的网络接口:"
if [ "$OS" = "linux" ]; then
    ip -o link show | awk -F': ' '{print $2}' | grep -v "lo" | sed 's/^/  - /'
    DEFAULT_IFACE=$(ip route get 8.8.8.8 2>/dev/null | grep -oP 'dev \K\S+' || ip link | grep 'state UP' | awk '{print $2}' | sed 's/://' | head -n 1)
else
    ifconfig -l | tr ' ' '\n' | grep -v "lo" | sed 's/^/  - /'
    DEFAULT_IFACE=$(route -n get default 2>/dev/null | grep 'interface' | awk '{print $2}')
fi
echo ""

# 配置输入
read -p "请输入主机 ID (INSPECTOR_HOST_ID): " INSPECTOR_HOST_ID
if [ -z "$INSPECTOR_HOST_ID" ]; then
  echo "错误: 必须填写主机 ID。"
  exit 1
fi

read -p "请输入服务端地址 (INSPECTOR_SERVER_URL) [默认: https://vps.lolicon.llc]: " INSPECTOR_SERVER_URL
INSPECTOR_SERVER_URL=${INSPECTOR_SERVER_URL:-https://vps.lolicon.llc}

read -p "请输入要监控的网卡名称 (INSPECTOR_NETWORK_IFACE) [默认: $DEFAULT_IFACE]: " INSPECTOR_NETWORK_IFACE
INSPECTOR_NETWORK_IFACE=${INSPECTOR_NETWORK_IFACE:-$DEFAULT_IFACE}

download_latest_binary "$INSTALL_DIR/$BINARY_NAME"

install_nexttrace

if [ "$OS" = "linux" ]; then
    echo "正在创建 systemd 服务..."
    cat <<EOF > "$SERVICE_PATH"
[Unit]
Description=Lolicon Monitor Agent
After=network.target

[Service]
Type=simple
User=root
Restart=on-failure
RestartSec=5s
ExecStart=$INSTALL_DIR/$BINARY_NAME
Environment="INSPECTOR_HOST_ID=$INSPECTOR_HOST_ID"
Environment="INSPECTOR_SERVER_URL=$INSPECTOR_SERVER_URL"
Environment="INSPECTOR_NETWORK_IFACE=$INSPECTOR_NETWORK_IFACE"

[Install]
WantedBy=multi-user.target
EOF

    echo "正在启动服务..."
    systemctl daemon-reload
    systemctl enable lolicon-monitor-agent
    systemctl start lolicon-monitor-agent

    echo ""
    echo "--- 安装完成 ---"
    echo "服务状态: systemctl status lolicon-monitor-agent"
    echo "查看日志: journalctl -u lolicon-monitor-agent -f"
    echo "如需卸载，请运行: sudo $0 uninstall"
else
    echo ""
    echo "--- 下载完成 ---"
    echo "提示: 本脚本暂不支持在 macOS 上自动创建服务。"
    echo "您可以手动运行探针:"
    echo "INSPECTOR_HOST_ID=$INSPECTOR_HOST_ID INSPECTOR_SERVER_URL=$INSPECTOR_SERVER_URL INSPECTOR_NETWORK_IFACE=$INSPECTOR_NETWORK_IFACE $INSTALL_DIR/$BINARY_NAME"
    echo "如需卸载，请运行: rm $INSTALL_DIR/$BINARY_NAME"
fi
