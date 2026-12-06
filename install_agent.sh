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
NEXTTRACE_DIR="/usr/local/libexec/inspector"
NEXTTRACE_PATH="$NEXTTRACE_DIR/nexttrace"
NEXTTRACE_VERSION="v1.7.6"
BINARY_NAME="lolicon-monitor-agent"
SERVICE_NAME="lolicon-monitor-agent.service"
SERVICE_PATH="/etc/systemd/system/$SERVICE_NAME"
FULL_BINARY_NAME="lolicon-monitor-agent-$OS-$BINARY_ARCH"
REPO="flben233/TyuVPSBenchmarkServer"

# 获取指定GitHub仓库最新release的tag名
fetch_latest_tag() {
    curl -fsS "https://api.github.com/repos/$1/releases/latest" | sed -n 's/^[[:space:]]*"tag_name":[[:space:]]*"\([^"]*\)".*/\1/p'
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

verify_nexttrace() {
    local checksum="$1" path="$2"
    if [ "$OS" = "darwin" ]; then
        printf '%s  %s\n' "$checksum" "$path" | shasum -a 256 -c - >/dev/null 2>&1
    else
        printf '%s  %s\n' "$checksum" "$path" | sha256sum -c - >/dev/null 2>&1
    fi
}

# 安装可选回程路由依赖；校验通过后才替换旧副本。
install_nexttrace() {
    local checksum
    case "$OS-$BINARY_ARCH" in
      linux-amd64) checksum="9f219ba91318a3e1534bd28c661ef8019da42825ed48257035c508962d007271" ;;
      linux-arm64) checksum="aeab456e2f8aebd62cd1dd2d6458d2ec57b38f5d707e196bab41f999ff898810" ;;
      linux-loong64) checksum="8e55ed498e4d201a1219bf7e2e88c8585ef1aad30f14834caf50ffcb340daf11" ;;
      linux-mips64le) checksum="5be1f7d8d6417f9bcce822544728d61ce89b39de86c53d9edcb29213c526e035" ;;
      darwin-amd64) checksum="d0e0cd7ed1ed4728968a2097f88d4650212eaf1c6687d1bf61311e7e5adb90db" ;;
      darwin-arm64) checksum="6e441056b9709b7b6862be82d946545a78784dd481a6fc18f738efc03fda93c3" ;;
      *)
        echo "警告: $OS-$BINARY_ARCH 暂无 NextTrace 预编译产物，跳过安装。"
        return 0
        ;;
    esac
    if [ -L "$NEXTTRACE_DIR" ] || ! mkdir -p "$NEXTTRACE_DIR"; then
        echo "警告: 无法准备 Agent 的 NextTrace 目录，跳过安装。"
        return 0
    fi
    if [ ! -L "$NEXTTRACE_PATH" ] && [ -x "$NEXTTRACE_PATH" ] && verify_nexttrace "$checksum" "$NEXTTRACE_PATH"; then
        return 0
    fi

    local nexttrace_url="https://github.com/nxtrace/NTrace-core/releases/download/$NEXTTRACE_VERSION/nexttrace-tiny_${OS}_${BINARY_ARCH}"
    local nexttrace_tmp
    if ! nexttrace_tmp=$(mktemp "$NEXTTRACE_DIR/.nexttrace.XXXXXX"); then
        echo "警告: 无法创建 NextTrace 临时文件，跳过安装。"
        return 0
    fi

    if curl -fsSL --connect-timeout 10 --max-time 120 -o "$nexttrace_tmp" "$nexttrace_url" \
        && verify_nexttrace "$checksum" "$nexttrace_tmp" \
        && chmod 755 "$nexttrace_tmp" \
        && [ ! -d "$NEXTTRACE_PATH" ] \
        && mv -f "$nexttrace_tmp" "$NEXTTRACE_PATH"; then
        echo "NextTrace 安装完成: $NEXTTRACE_PATH"
    else
        rm -f "$nexttrace_tmp" || true
        echo "警告: NextTrace 安装或校验失败，保留原有副本。"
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
    if [ ! -L "$NEXTTRACE_DIR" ] && [ -d "$NEXTTRACE_DIR" ]; then
        if [ -f "$NEXTTRACE_PATH" ] || [ -L "$NEXTTRACE_PATH" ]; then
            rm -f "$NEXTTRACE_PATH"
        fi
        rmdir "$NEXTTRACE_DIR" 2>/dev/null || true
    fi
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
        echo "如需卸载，请运行: $0 uninstall"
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
    echo "如需卸载，请运行: $0 uninstall"
fi
