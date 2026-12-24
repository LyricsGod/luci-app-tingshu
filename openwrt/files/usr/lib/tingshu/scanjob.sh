#!/bin/sh
#
# 听书 · 书库扫描后台任务入口（LuCI 与 cgi-ts/scan 都调这里）
#
# 新服务（tingshu-server）在跑就转发给它的本地控制 socket；
# 没装新服务、或新服务没起来时，退回旧的后台任务脚本。
#
# 用法（与旧脚本完全一致）：
#   scanjob.sh start          启动扫描（已在跑则返回当前状态）
#   scanjob.sh stop           取消正在跑的扫描
#   scanjob.sh status         输出状态 JSON
#   scanjob.sh wait [N]       最多等 N 秒直到结束
#   scanjob.sh log [N]        最近 N 行日志
#
# 输出永远是合法 JSON，LuCI 端不需要改。

# 三个路径都可以用环境变量覆盖（测试、或者二进制装在别处时用）
SERVER_BIN=${TINGSHU_SERVER_BIN:-/usr/bin/tingshu-server}
CTL_SOCKET=${TINGSHU_CTL_SOCKET:-/tmp/tingshu/ctl.sock}
LEGACY=${TINGSHU_SCANJOB_LEGACY:-/usr/lib/tingshu/scanjob-legacy.sh}

action="${1:-status}"
n="${2:-}"

# LuCI 状态探测用：新服务在跑就返回 0 + {"ok":true}，否则返回 1。
# 走这个脚本而不是直接 exec 二进制，是因为 rpcd ACL 只放行这个路径。
if [ "$action" = "ping" ]; then
	if [ -x "$SERVER_BIN" ] && [ -S "$CTL_SOCKET" ]; then
		if "$SERVER_BIN" ctl --socket "$CTL_SOCKET" ping >/dev/null 2>&1; then
			printf '{"ok":true}\n'
			exit 0
		fi
	fi
	printf '{"ok":false,"error":"new server not running"}\n'
	exit 1
fi

if [ -x "$SERVER_BIN" ] && [ -S "$CTL_SOCKET" ]; then
	if "$SERVER_BIN" ctl --socket "$CTL_SOCKET" ping >/dev/null 2>&1; then
		if [ -n "$n" ]; then
			exec "$SERVER_BIN" ctl --socket "$CTL_SOCKET" scan "$action" "$n"
		fi
		exec "$SERVER_BIN" ctl --socket "$CTL_SOCKET" scan "$action"
	fi
fi

if [ -x "$LEGACY" ]; then
	exec "$LEGACY" "$@"
fi

echo "听书服务未运行，无法执行扫描任务" >&2
exit 1
