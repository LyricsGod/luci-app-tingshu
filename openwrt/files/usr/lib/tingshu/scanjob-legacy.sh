#!/bin/sh
#
# 听书 · 书库扫描后台任务
#
# 为什么要后台跑：
#   整库扫描在网盘挂载上要几十秒，而 LuCI 的 fs.exec 走 ubus：
#   浏览器端 XHR 上限 20 秒（luci.js 报 "XHR request timed out"），
#   rpcd 上限 30 秒。同步等待必然超时。
#   改成「点一下立刻返回 + 轮询状态」，扫多久都不会断，
#   关掉页面/切走标签任务照跑，进度也能看到。
#
# 用法：
#   scanjob.sh start     启动扫描（已在跑则直接返回当前状态）
#   scanjob.sh stop      取消正在跑的扫描
#   scanjob.sh status    输出状态 JSON（永远输出合法 JSON）
#   scanjob.sh wait [N]  最多等 N 秒（默认 120）直到结束，输出最终状态
#   scanjob.sh log [N]   输出最近 N 行日志（默认 40）
#
# 状态文件是 key=value，输出时才转成 JSON —— 比直接维护 JSON 稳，
# 不用管转义和并发写坏。
#

STATE=/tmp/tingshu-scanjob.state
PHASE=/tmp/tingshu-scanjob.phase
LOGF=/tmp/tingshu-scanjob.log
LOCK=/tmp/tingshu-scanjob.lock
SCAN="${TINGSHU_SCAN_BIN:-/usr/lib/tingshu/scan.sh}"
WWW_DIR="${TINGSHU_WWW_DIR:-/tmp/tingshu/www}"

now() { date +%s 2>/dev/null || echo 0; }

# PID 会被系统复用，光看 /proc/<pid> 在不在会误判「还在跑」。
# 这里额外核对 cmdline 里是不是我们的 worker / scan.sh。
pid_alive() {
	local p
	p="$1"
	case "$p" in ''|*[!0-9]*) return 1 ;; esac
	[ -d "/proc/$p" ] || return 1
	tr '\0' ' ' < "/proc/$p/cmdline" 2>/dev/null | grep -q 'scanjob\|scan\.sh' || return 1
	return 0
}

log() { printf '[%s] %s\n' "$(date '+%Y-%m-%d %H:%M:%S')" "$*" >> "$LOGF" 2>/dev/null; }

get_kv() {
	sed -n "s/^$1=//p" "$STATE" 2>/dev/null | head -n 1
}

# 单行写入一个键：先删旧行再追加，最后整体 mv 替换，避免读到半个文件
set_kv() {
	local k v tmp
	k="$1"
	v="$(printf '%s' "${2:-}" | tr -d '\r\n\t')"
	tmp="$STATE.tmp.$$"
	if [ -f "$STATE" ]; then
		sed -e "/^$k=/d" "$STATE" > "$tmp" 2>/dev/null
	else
		: > "$tmp"
	fi
	printf '%s=%s\n' "$k" "$v" >> "$tmp"
	mv -f "$tmp" "$STATE" 2>/dev/null
}

jesc() {
	printf '%s' "${1:-}" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g'
}

do_status() {
	local st pid started finished books tracks err ph root el
	if [ ! -f "$STATE" ]; then
		printf '{"ok":true,"state":"idle","pid":0,"started":0,"finished":0,"elapsed":0,"phase":"","books":0,"tracks":0,"error":"","root":""}\n'
		return 0
	fi

	st=$(get_kv state)
	pid=$(get_kv pid)
	started=$(get_kv started)
	finished=$(get_kv finished)
	books=$(get_kv books)
	tracks=$(get_kv tracks)
	err=$(get_kv error)
	root=$(get_kv root)

	# 状态还是 running 但进程已经没了（被强杀 / 重启 / OOM）→ 判定为中断
	if [ "$st" = "running" ] && [ -n "$pid" ] && ! pid_alive "$pid"; then
		st="failed"
		err="扫描进程已退出（可能被中断，或路由器重启过）"
		set_kv state "$st"
		set_kv error "$err"
		set_kv finished "$(now)"
		finished=$(get_kv finished)
	fi

	# 运行中的阶段以 phase 文件为准（scan.sh 实时写），更细
	if [ "$st" = "running" ] && [ -f "$PHASE" ]; then
		ph=$(head -c 200 "$PHASE" 2>/dev/null)
	else
		ph=$(get_kv phase)
	fi

	case "$st" in
		running|starting) el=$(( $(now) - ${started:-0} )) ;;
		*)                el=$(( ${finished:-0} - ${started:-0} )) ;;
	esac
	[ -z "$el" ] && el=0
	[ "$el" -lt 0 ] 2>/dev/null && el=0

	printf '{"ok":true,"state":"%s","pid":%s,"started":%s,"finished":%s,"elapsed":%s,"phase":"%s","books":%s,"tracks":%s,"error":"%s","root":"%s"}\n' \
		"${st:-idle}" "${pid:-0}" "${started:-0}" "${finished:-0}" "$el" \
		"$(jesc "$ph")" "${books:-0}" "${tracks:-0}" "$(jesc "$err")" "$(jesc "$root")"
	return 0
}

do_start() {
	local st i
	st=$(get_kv state)
	if [ "$st" = "running" ] || [ "$st" = "starting" ]; then
		do_status
		return 0
	fi

	: > "$STATE" 2>/dev/null
	set_kv state starting
	set_kv pid 0
	set_kv started "$(now)"
	set_kv finished 0
	set_kv books 0
	set_kv tracks 0
	set_kv phase "正在启动扫描"
	set_kv error ""
	set_kv root ""
	rm -f "$PHASE" 2>/dev/null
	: > "$LOGF" 2>/dev/null

	# setsid：脱离 uhttpd/rpcd 的进程组，CGI 结束或超时被杀也带不走它。
	# 输出全部重定向到日志文件，绝不能留在 ubus 的管道上 ——
	# 否则 file exec 会一直等 EOF，又变成超时。
	setsid sh "$0" __worker </dev/null >>"$LOGF" 2>&1 &

	# 等 worker 真正进入 running（最多 2 秒），让前端立刻看到进度。
	# busybox 的 sleep 未必支持小数，所以统一用 1 秒，最多两次。
	i=0
	while [ "$i" -lt 2 ]; do
		st=$(get_kv state)
		[ "$st" = "running" ] && break
		sleep 1
		i=$((i + 1))
	done
	do_status
}

do_worker() {
	exec 9>"$LOCK" 2>/dev/null
	if command -v flock >/dev/null 2>&1; then
		if ! flock -n 9; then
			log "另一个扫描任务正在运行，本次跳过"
			set_kv state done
			set_kv phase "已有扫描在跑，已跳过"
			set_kv finished "$(now)"
			return 0
		fi
	fi

	set_kv state running
	set_kv pid "$$"
	set_kv started "$(now)"
	set_kv phase "正在读取目录"

	local out rc last books tracks root
	# 9>&- 必须带上：scan.sh 内部会把「时长预热」放到后台子进程里跑几分钟，
	# 子进程会继承所有打开的文件描述符。不关掉 9 号 fd 的话，
	# 预热进程会一直替我们把扫描锁攥在手里，下一次点扫描就会误判「已有扫描在跑」。
	out=$(TINGSHU_WWW_DIR="$WWW_DIR" TINGSHU_SCAN_PHASE="$PHASE" "$SCAN" 2>&1 9>&-)
	rc=$?
	printf '%s\n' "$out" >> "$LOGF"

	last=$(printf '%s' "$out" | grep '"books"' | tail -n 1)
	books=$(printf '%s' "$last" | sed -n 's/.*"books":\([0-9][0-9]*\).*/\1/p')
	tracks=$(printf '%s' "$last" | sed -n 's/.*"tracks":\([0-9][0-9]*\).*/\1/p')
	root=$(printf '%s' "$last" | sed -n 's/.*"root":"\([^"]*\)".*/\1/p')

	set_kv books "${books:-0}"
	set_kv tracks "${tracks:-0}"
	set_kv root "${root:-}"
	set_kv finished "$(now)"
	rm -f "$PHASE" 2>/dev/null

	if [ "$rc" -eq 0 ]; then
		set_kv state done
		set_kv phase "完成"
		set_kv error ""
		log "扫描完成：${books:-0} 本书 / ${tracks:-0} 个音频"
	else
		set_kv state failed
		set_kv phase "扫描失败"
		set_kv error "扫描脚本返回码 $rc，详见日志"
		log "扫描失败，返回码 $rc"
	fi
	return 0
}

do_wait() {
	local limit i st
	limit="${1:-120}"
	case "$limit" in ''|*[!0-9]*) limit=120 ;; esac
	i=0
	while [ "$i" -lt "$limit" ]; do
		st=$(get_kv state)
		case "$st" in
			running|starting) sleep 1; i=$((i + 1)) ;;
			*) break ;;
		esac
	done
	do_status
}

do_stop() {
	local pid i
	pid=$(get_kv pid)
	if [ "$(get_kv state)" != "running" ] || ! pid_alive "$pid"; then
		set_kv state done
		set_kv phase "已取消"
		set_kv finished "$(now)"
		do_status
		return 0
	fi

	# 先 TERM 让 scan.sh 走 trap 清临时目录，5 秒不走再 KILL
	kill -TERM "$pid" 2>/dev/null
	i=0
	while pid_alive "$pid" && [ "$i" -lt 5 ]; do
		sleep 1
		i=$((i + 1))
	done
	pid_alive "$pid" && kill -9 "$pid" 2>/dev/null

	rm -f "$PHASE" 2>/dev/null
	set_kv state cancelled
	set_kv phase "已取消"
	set_kv finished "$(now)"
	set_kv error ""
	log "扫描已被手动取消"
	do_status
}

case "${1:-status}" in
	start)    do_start ;;
	stop)     do_stop ;;
	status)   do_status ;;
	wait)     do_wait "${2:-120}" ;;
	log)      tail -n "${2:-40}" "$LOGF" 2>/dev/null ;;
	__worker) do_worker ;;
	*)
		echo "usage: scanjob.sh start|stop|status|wait [N]|log [N]" >&2
		exit 2
		;;
esac
