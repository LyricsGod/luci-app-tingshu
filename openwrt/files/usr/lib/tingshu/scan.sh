#!/bin/sh
#
# 听书 · 书库扫描脚本
# 把「书架目录」下的有声书整理成网页端能读的 library.json
#
# 输出：$TINGSHU_WWW_DIR/library.json   （默认 /tmp/tingshu/www/library.json）
# 同时向 stdout 打印一行摘要，供 LuCI 显示结果
#
# 性能说明（重要）：
#   老版本对每个音频文件都调用一次 basename + sed + tr，15755 个音频 ≈ 6 万次
#   fork。在 rclone/网盘挂载上实测 24~40 秒，直接撞穿 LuCI 的 20 秒 XHR 上限
#   （报 "XHR request timed out"）和 rpcd 的 30 秒 ubus 上限。
#   现在改成：find 一次 → sort → awk 单进程组装 JSON，整库 1~2 秒完成。
#

WWW_DIR="${TINGSHU_WWW_DIR:-/tmp/tingshu/www}"
BOOKS_DIR="${TINGSHU_BOOKS_DIR:-}"
LIB_DIR="${TINGSHU_LIB_DIR:-/usr/lib/tingshu}"
# 后台任务（scanjob.sh）通过这个文件实时显示「正在读取目录 / 正在生成索引」，
# 单独跑 scan.sh 时它不存在，全部调用都静默跳过。
PHASE_FILE="${TINGSHU_SCAN_PHASE:-}"
PERL="$(command -v perl 2>/dev/null)"
DUR_CACHE="/etc/tingshu/durations"
WARM_LOCK="/tmp/tingshu-warm.lock"
# 单本书算时长最多等这么多秒，超时就杀掉。网盘挂载读文件会卡在 D 状态，
# 不设上限会越积越多（之前一次扫描就留下 3 个杀不掉的 perl）。
WARM_MAX=60
# 锁超过这么久没释放，当成上次扫描留下的僵尸锁
WARM_LOCK_TTL=1800

if [ -z "$BOOKS_DIR" ]; then
	if [ -f /lib/functions.sh ] && [ -f /etc/config/tingshu ]; then
		. /lib/functions.sh
		config_load tingshu
		config_get BOOKS_DIR main books_dir /mnt/audiobooks
	else
		BOOKS_DIR=/mnt/audiobooks
	fi
fi

OUT="$WWW_DIR/library.json"
mkdir -p "$WWW_DIR" 2>/dev/null

# 清理上次被强杀留下的临时目录。正常退出会走 trap 自己删掉，
# 只有被 kill -9 / 断电才会留下。一次扫描只要几秒，10 分钟足够判定为残留，
# 同时也不会误删正在并发跑的另一个扫描。
find /tmp -maxdepth 1 -name 'tingshu-scan.*' -mmin +10 2>/dev/null \
	| while IFS= read -r d; do rm -rf "$d" 2>/dev/null; done

# 保证 media 指向当前书架目录：在 LuCI 改了「书架目录」却只点「重新扫描」、
# 没点「保存并应用」（不会重启服务）时，软链还指着旧路径，就会出现
# 索引是新的、封面和音频却全部 404 的情况。
MEDIA_LINK="$WWW_DIR/media"
if ! mount 2>/dev/null | grep -q " on $MEDIA_LINK "; then
	if [ "$(readlink "$MEDIA_LINK" 2>/dev/null)" != "$BOOKS_DIR" ]; then
		rm -f "$MEDIA_LINK" 2>/dev/null
		ln -sfn "$BOOKS_DIR" "$MEDIA_LINK" 2>/dev/null
	fi
fi

phase() {
	[ -n "$PHASE_FILE" ] || return 0
	printf '%s' "$1" > "$PHASE_FILE" 2>/dev/null
	return 0
}

TMP="$(mktemp -d /tmp/tingshu-scan.XXXXXX)" || exit 1
trap 'rm -rf "$TMP"' EXIT

BOOKS_JSON="$TMP/books.json"
: > "$BOOKS_JSON"

book_count=0
track_count=0
error_msg=""

# 扫描后顺带把章节时长算好并落盘（/etc 持久，重启不丢），之后打开书籍页
# 直接命中缓存。书库常在网盘/CIFS 上，读文件偶尔会卡死，所以：
#   · 放到后台跑，绝不拖住扫描结果
#   · 每本加墙钟上限（WARM_MAX 秒），超时就 kill，防止 D 状态进程堆积
#   · 用带过期时间的锁避免多次扫描时重复堆积
warm_durations() {
	[ -n "$PERL" ] || return 0
	[ -f "$LIB_DIR/durations.pl" ] || return 0

	if [ -f "$WARM_LOCK" ]; then
		now=$(date +%s 2>/dev/null || echo 0)
		mt=$(date -r "$WARM_LOCK" +%s 2>/dev/null || echo 0)
		if [ "$mt" -gt 0 ] && [ $((now - mt)) -gt "$WARM_LOCK_TTL" ]; then
			rm -f "$WARM_LOCK" 2>/dev/null
		fi
	fi
	[ -f "$WARM_LOCK" ] && return 0
	: > "$WARM_LOCK" 2>/dev/null || return 0

	(
		mkdir -p "$DUR_CACHE" 2>/dev/null
		for d in "$BOOKS_DIR"/*/; do
			[ -d "$d" ] || continue
			slash="${d%/}"
			rel="${slash#"$BOOKS_DIR"/}"
			[ -n "$rel" ] || continue
			key="$(printf '%s' "$rel" | md5sum | cut -d' ' -f1)"
			[ -n "$key" ] || continue
			[ -s "$DUR_CACHE/$key.json" ] && continue
			"$PERL" "$LIB_DIR/durations.pl" --books "$BOOKS_DIR" \
				--rel "$rel" --cache "$DUR_CACHE/$key.json" >/dev/null 2>&1 &
			wpid=$!
			n=0
			while [ -d "/proc/$wpid" ] && [ "$n" -lt "$WARM_MAX" ]; do
				sleep 1
				n=$((n + 1))
			done
			if [ -d "/proc/$wpid" ]; then
				kill -9 "$wpid" 2>/dev/null
				sleep 1
				# 还赖着不走，说明卡在 FUSE/网盘读上（D 状态杀不掉）。
				# 这时候继续跑下一本只会再堆一个僵尸，直接放弃整轮预热。
				if [ -d "/proc/$wpid" ]; then
					logger -t tingshu "时长预热卡死（$rel），放弃本轮"
					break
				fi
			fi
		done
		rm -f "$WARM_LOCK"
	) >/dev/null 2>&1 &
}

if [ ! -d "$BOOKS_DIR" ]; then
	error_msg="书架目录不存在：$BOOKS_DIR"
else
	phase "正在读取目录（文件多时需要几秒）"
	# ---- 1) 一次 find 拿到所有音频，sort 让同一本书的条目连续 ----
	# -mindepth 2：书架根目录的散装音频单独处理，不进书的分组
	# -maxdepth 7：等于原来「每本书内部 6 层」（书目录本身算第 1 层）
	find "$BOOKS_DIR" -mindepth 2 -maxdepth 7 -type f \( \
		-iname '*.mp3' -o -iname '*.m4a' -o -iname '*.m4b' -o -iname '*.aac' -o \
		-iname '*.ogg' -o -iname '*.oga' -o -iname '*.opus' -o \
		-iname '*.wav' -o -iname '*.flac' -o -iname '*.webm' \
	\) 2>/dev/null | sort > "$TMP/books.txt"

	phase "正在查找封面"
	# ---- 2) 封面：只 stat 一层子目录，10 本书 × 9 个候选名，纯内建测试无 fork ----
	: > "$TMP/covers.txt"
	for d in "$BOOKS_DIR"/*/; do
		[ -d "$d" ] || continue
		base="${d%/}"
		rel="${base#"$BOOKS_DIR"/}"
		[ -n "$rel" ] || continue
		for c in cover.jpg cover.jpeg cover.png folder.jpg folder.png poster.jpg front.jpg 封面.jpg 封面.png; do
			if [ -f "$base/$c" ]; then
				printf '%s\t%s\n' "$rel" "$rel/$c" >> "$TMP/covers.txt"
				break
			fi
		done
	done

	phase "正在生成书库索引"
	# ---- 3) awk 单进程拼 JSON：去前缀、转义、按书分组 ----
	# 转义规则与老版 esc() 一致：反斜杠和双引号转义，去掉 CR/LF/TAB
	awk -v PREFIX="$BOOKS_DIR" -v COVERS="$TMP/covers.txt" -v OUTJ="$BOOKS_JSON" '
	function esc(s) {
		gsub(/\\/, "\\\\", s)
		gsub(/"/, "\\\"", s)
		gsub(/[\r\n\t]/, "", s)
		return s
	}
	function emit(   i, s, head) {
		if (ntr == 0) return
		s = ""
		for (i = 1; i <= ntr; i++) { if (i > 1) s = s ","; s = s trk[i] }
		head = "{\"id\":\"" esc(cur) "\",\"title\":\"" esc(cur) "\""
		if (cur in cov) head = head ",\"cover\":\"" esc(cov[cur]) "\""
		printf "%s\n", head ",\"tracks\":[" s "]}" >> OUTJ
		nb++; nt += ntr; ntr = 0
	}
	BEGIN {
		while ((getline line < COVERS) > 0) {
			split(line, a, "\t")
			cov[a[1]] = a[2]
		}
		close(COVERS)
	}
	{
		rel = $0
		if (index(rel, PREFIX) == 1) rel = substr(rel, length(PREFIX) + 1)
		sub(/^\/+/, "", rel)
		p = index(rel, "/")
		if (p > 0) key = substr(rel, 1, p - 1); else key = rel
		if (key != cur) { emit(); cur = key }
		b = rel
		sub(/.*\//, "", b)
		t = b
		sub(/\.[^.]*$/, "", t)
		trk[++ntr] = "{\"title\":\"" esc(t) "\",\"path\":\"" esc(rel) "\"}"
	}
	END { emit(); printf "%d %d\n", nb + 0, nt + 0 }
	' "$TMP/books.txt" > "$TMP/count.txt"

	read b_count t_count < "$TMP/count.txt" 2>/dev/null
	book_count=${b_count:-0}
	track_count=${t_count:-0}

	# ---- 4) 书架根目录里的散装音频，单独收成一本（排在最后，与老版一致）----
	find "$BOOKS_DIR" -maxdepth 1 -type f \( \
		-iname '*.mp3' -o -iname '*.m4a' -o -iname '*.m4b' -o -iname '*.aac' -o \
		-iname '*.ogg' -o -iname '*.oga' -o -iname '*.opus' -o \
		-iname '*.wav' -o -iname '*.flac' -o -iname '*.webm' \
	\) 2>/dev/null | sort > "$TMP/root.txt"

	if [ -s "$TMP/root.txt" ]; then
		awk -v PREFIX="$BOOKS_DIR" -v OUTJ="$BOOKS_JSON" '
		function esc(s) {
			gsub(/\\/, "\\\\", s)
			gsub(/"/, "\\\"", s)
			gsub(/[\r\n\t]/, "", s)
			return s
		}
		{
			rel = $0
			if (index(rel, PREFIX) == 1) rel = substr(rel, length(PREFIX) + 1)
			sub(/^\/+/, "", rel)
			b = rel
			sub(/.*\//, "", b)
			t = b
			sub(/\.[^.]*$/, "", t)
			if (n++) s = s ","
			s = s "{\"title\":\"" esc(t) "\",\"path\":\"" esc(rel) "\"}"
		}
		END {
			if (n > 0) {
				printf "%s\n", "{\"id\":\"__root__\",\"title\":\"散装音频\",\"root\":true,\"tracks\":[" s "]}" >> OUTJ
				printf "%d\n", n
			} else {
				printf "0\n"
			}
		}
		' "$TMP/root.txt" > "$TMP/rootcount.txt"
		read r_count < "$TMP/rootcount.txt" 2>/dev/null
		r_count=${r_count:-0}
		book_count=$((book_count + r_count))
		track_count=$((track_count + r_count))
	fi

	[ "$book_count" -eq 0 ] && [ -z "$error_msg" ] \
		&& error_msg="$BOOKS_DIR 里没有找到音频文件（支持 mp3 / m4a / aac / ogg / flac / wav）"
fi

phase "正在写入 library.json"
# 把每行对象拼成数组
books_inline="$(sed -e 's/$/,/' "$BOOKS_JSON" | tr -d '\n' | sed -e 's/,$//')"

# 先写临时文件再 mv：手机端/网页端可能正在读 library.json，
# 直接覆盖会让它们读到半截 JSON（书架突然变空，刷新又好了）。
{
	printf '{"generated":%s,"root":"%s"' "$(date +%s)" "$(printf '%s' "$BOOKS_DIR" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')"
	[ -n "$error_msg" ] && printf ',"error":"%s"' "$(printf '%s' "$error_msg" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')"
	printf ',"books":[%s]}\n' "$books_inline"
} > "$OUT.tmp.$$" && mv -f "$OUT.tmp.$$" "$OUT"
chmod 644 "$OUT" 2>/dev/null

phase "正在后台预热章节时长"
# 预热时长缓存：失败也不影响书库索引，所以放最后且忽略返回值
warm_durations

printf '{"books":%d,"tracks":%d,"root":"%s"}\n' "$book_count" "$track_count" \
	"$(printf '%s' "$BOOKS_DIR" | sed -e 's/\\/\\\\/g' -e 's/"/\\"/g')"
exit 0
