#!/bin/sh
# 旧实现（uhttpd + shell CGI）与新实现（tingshu-server）在同一份合成数据上的对比。
#
# 用法：
#   sh server/scripts/bench-compare.sh            # 默认规模
#   BOOKS_N=300 TRACKS_N=80 ROUNDS=25 sh server/scripts/bench-compare.sh
#   KEEP=1 sh server/scripts/bench-compare.sh     # 保留临时目录便于排查
#
# 依赖：go、python3、curl、uhttpd、perl（缺 perl 时跳过时长对比）。
# 不会往 /etc 写任何东西：旧 scan.sh 用的是临时 lib 目录（去掉了 durations.pl，
# 避免它往 /etc/tingshu/durations 预热）；时长对比直接调用 durations.pl，不带 --cache。
#
# 两边都用同一份会话 cookie 走真实鉴权（不靠 TINGSHU_AUTH_DISABLED，
# 因为 uhttpd 不一定会把自己的环境变量透传给 CGI）。

set -eu

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
BIN=${BIN:-}
WORK=${WORK:-$(mktemp -d /tmp/tingshu-bench.XXXXXX)}
BOOKS=$WORK/books
DATA=$WORK/data
WWW=$WORK/www
LIB=$WORK/lib
NEW_PORT=${NEW_PORT:-8791}
OLD_PORT=${OLD_PORT:-8792}
BOOKS_N=${BOOKS_N:-120}
TRACKS_N=${TRACKS_N:-60}
META_N=${META_N:-100}
PROG_N=${PROG_N:-300}
ROUNDS=${ROUNDS:-15}

OLD_PID=""
NEW_PID=""

# busybox 的 date 不支持 %N，统一用 python 取毫秒
now_ms() { python3 -c 'import time; print(int(time.time() * 1000))'; }

cleanup() {
	[ -n "$OLD_PID" ] && kill "$OLD_PID" 2>/dev/null || true
	[ -n "$NEW_PID" ] && kill "$NEW_PID" 2>/dev/null || true
	if [ "${KEEP:-0}" != "1" ]; then
		rm -rf "$WORK"
	else
		echo "临时目录保留：$WORK"
	fi
}
trap cleanup EXIT INT TERM

if [ -z "$BIN" ]; then
	BIN=$WORK/tingshu-server
	echo "== 编译新服务 =="
	(cd "$ROOT/server" && CGO_ENABLED=0 go build -trimpath -ldflags "-s -w" -o "$BIN" ./cmd/tingshu-server)
fi

echo "== 生成合成数据（${BOOKS_N} 本 × ${TRACKS_N} 章，${META_N} 份元数据，${PROG_N} 条进度）=="
mkdir -p "$BOOKS" "$DATA/users/admin/progress" "$DATA/meta" "$WWW/cgi-ts" "$WORK/sess" "$WORK/sess-new" "$WORK/run"
python3 - "$BOOKS" "$DATA" "$META_N" "$PROG_N" "$BOOKS_N" "$TRACKS_N" <<'PY'
import json, os, sys

books, data, meta_n, prog_n, books_n, tracks_n = sys.argv[1:7]
meta_n, prog_n, books_n, tracks_n = int(meta_n), int(prog_n), int(books_n), int(tracks_n)

def mp3(frames):
    out = bytearray()
    for _ in range(frames):
        f = bytearray(417)
        f[0], f[1], f[2], f[3] = 0xFF, 0xFB, 0x90, 0x00
        out += f
    return bytes(out)

for b in range(books_n):
    d = os.path.join(books, f"book{b:03d}")
    os.makedirs(d, exist_ok=True)
    for t in range(tracks_n):
        with open(os.path.join(d, f"{t:03d}.mp3"), "wb") as f:
            f.write(b"")
    with open(os.path.join(d, "cover.jpg"), "wb") as f:
        f.write(b"\xff\xd8\xff\xe0" + b"0" * 2048)

# 一本带真实帧头的书，用于时长对比
dur = os.path.join(books, "durtest")
os.makedirs(dur, exist_ok=True)
for t in range(30):
    with open(os.path.join(dur, f"{t:03d}.mp3"), "wb") as f:
        f.write(mp3(120))

cover = "A" * 40000  # 约 30KB 原图，base64 后 40KB
for i in range(meta_n):
    with open(os.path.join(data, "meta", f"{i:04x}.json"), "w", encoding="utf-8") as f:
        json.dump({
            "id": f"{i:04x}",
            "title": f"书名{i}",
            "desc": "简介" * 20,
            "palette": i % 6,
            "cover": cover,
            "coverType": "image/jpeg",
            "updatedAt": 1700000000000 + i,
        }, f, ensure_ascii=False)

home = os.path.join(data, "users", "admin")
with open(os.path.join(home, "account"), "w") as f:
    f.write("role=admin\nsalt=0123456789abcdef\nhash=$6$0123456789abcdef$x\ncreated=1\n")
for i in range(prog_n):
    with open(os.path.join(home, "progress", f"{i:04x}.json"), "w") as f:
        json.dump({"index": i % tracks_n, "time": 123.45, "done": [1, 2, 3], "updatedAt": 1700000000000 + i}, f)
with open(os.path.join(home, "collections.json"), "w", encoding="utf-8") as f:
    json.dump([{"id": f"c{i}", "name": f"合集{i}", "bookIds": [f"net:book{i:03d}"], "createdAt": i, "updatedAt": i} for i in range(20)], f, ensure_ascii=False)
with open(os.path.join(home, "pausemarks.json"), "w", encoding="utf-8") as f:
    json.dump({"items": [{"id": f"p{i}", "bookId": f"net:book{i:03d}", "time": 12.5, "source": "app"} for i in range(100)], "removed": {}}, f)
with open(os.path.join(home, "layout.json"), "w") as f:
    f.write('{"columns":3}')
PY

# 两边共用一个会话 token（新旧会话目录各放一份，格式相同）
TOKEN=$(python3 -c 'import secrets; print(secrets.token_hex(32))')
EXP=$(( $(date +%s) + 86400 ))
for d in "$WORK/sess" "$WORK/sess-new"; do
	printf 'admin\nadmin\n%s\n' "$EXP" > "$d/$TOKEN"
	chmod 600 "$d/$TOKEN"
done
COOKIE="Cookie: tingshu_session=$TOKEN"

# ---- 旧实现 ----
echo "== 准备旧实现（uhttpd + shell CGI）=="
cp -r "$ROOT/openwrt/files/usr/lib/tingshu" "$LIB"
rm -f "$LIB/durations.pl"   # 避免 scan.sh 往 /etc 预热时长
cp "$ROOT"/openwrt/src/www/* "$WWW/" 2>/dev/null || true

# uhttpd 的 cgi_main 会 clearenv()，父进程环境变量不会传给 CGI，
# 所以这里给每个接口包一层 wrapper，在脚本内部导出 TINGSHU_* 再 exec 真正的 CGI。
for src in "$LIB"/api/*; do
	name=${src##*/}
	cat > "$WWW/cgi-ts/$name" <<EOF
#!/bin/sh
export TINGSHU_LIB_DIR='$LIB'
export TINGSHU_USERS_DIR='$DATA/users'
export TINGSHU_SESSIONS_DIR='$WORK/sess'
export TINGSHU_META_DIR='$DATA/meta'
export TINGSHU_WWW_DIR='$WWW'
export TINGSHU_BOOKS_DIR='$BOOKS'
exec sh '$LIB/api/$name'
EOF
	chmod 755 "$WWW/cgi-ts/$name"
done
ln -sfn "$BOOKS" "$WWW/media"

echo "-- 旧 scan.sh（同步阻塞）--"
SCAN_START=$(now_ms)
TINGSHU_WWW_DIR=$WWW TINGSHU_BOOKS_DIR=$BOOKS TINGSHU_LIB_DIR=$LIB \
	sh "$LIB/scan.sh" > "$WORK/scan-old.json" 2>/dev/null || true
SCAN_END=$(now_ms)
OLD_SCAN_MS=$(( SCAN_END - SCAN_START ))
echo "旧扫描：${OLD_SCAN_MS} ms  $(head -c 200 "$WORK/scan-old.json" 2>/dev/null)"

env TINGSHU_LIB_DIR=$LIB \
	TINGSHU_USERS_DIR=$DATA/users \
	TINGSHU_SESSIONS_DIR=$WORK/sess \
	TINGSHU_META_DIR=$DATA/meta \
	TINGSHU_WWW_DIR=$WWW \
	TINGSHU_BOOKS_DIR=$BOOKS \
	uhttpd -f -h "$WWW" -p "127.0.0.1:$OLD_PORT" -I index.html -D -x /cgi-ts > "$WORK/uhttpd.log" 2>&1 &
OLD_PID=$!

# ---- 新实现 ----
echo "== 启动新实现（tingshu-server）=="
"$BIN" -listen "127.0.0.1:$NEW_PORT" -books "$BOOKS" -data "$DATA" \
	-users "$DATA/users" -meta "$DATA/meta" -sessions "$WORK/sess-new" \
	-static "$ROOT/openwrt/src/www" -run "$WORK/run" -legacy-www "$WORK/run/www" \
	-ctl "$WORK/run/ctl.sock" -flush 1s > "$WORK/new.log" 2>&1 &
NEW_PID=$!

# 等两边就绪
i=0
while [ $i -lt 30 ]; do
	if curl -fsS -m 2 -o /dev/null -H "$COOKIE" "http://127.0.0.1:$OLD_PORT/cgi-ts/layout" 2>/dev/null &&
		curl -fsS -m 2 -o /dev/null -H "$COOKIE" "http://127.0.0.1:$NEW_PORT/cgi-ts/layout" 2>/dev/null; then
		break
	fi
	i=$((i + 1))
	sleep 1
done

# 等新服务首次扫描结束，再显式重扫一次量耗时（期间接口可用）
python3 - "$NEW_PORT" "$TOKEN" <<'PY'
import json, sys, time, urllib.request

port, token = sys.argv[1], sys.argv[2]
base = f"http://127.0.0.1:{port}"
headers = {"Cookie": f"tingshu_session={token}"}

def get(path):
    req = urllib.request.Request(base + path, headers=headers)
    return json.load(urllib.request.urlopen(req, timeout=10))

def post(path):
    req = urllib.request.Request(base + path, headers=headers, method="POST")
    return urllib.request.urlopen(req, timeout=10).read()

deadline = time.time() + 60
while get("/cgi-ts/scan?action=status")["state"] not in ("done", "failed", "cancelled"):
    if time.time() > deadline:
        raise SystemExit("首次扫描超时")
    time.sleep(0.05)

post("/cgi-ts/scan?action=start")
t0 = time.time()
while True:
    st = get("/cgi-ts/scan?action=status")
    if st["state"] in ("done", "failed", "cancelled"):
        break
    time.sleep(0.005)
print(f"新扫描：{int((time.time() - t0) * 1000)} ms（后台进行，期间接口一直可用；{st['books']} 本 / {st['tracks']} 章）")
PY

# ---- 测量 ----
median() { sort -n | awk '{a[NR]=$1} END{if(NR==0){print "0"}else{print a[int((NR+1)/2)]}}'; }

measure() { # $1=url，其余为额外 curl 参数
	url=$1
	shift
	_n=0
	_times=""
	_bytes=""
	while [ $_n -lt "$ROUNDS" ]; do
		out=$(curl -s -o /dev/null -w '%{time_total} %{size_download}' -m 30 -H "$COOKIE" "$@" "$url" 2>/dev/null || echo "0 0")
		_times="$_times
$(echo "$out" | awk '{print $1}')"
		_bytes="$_bytes
$(echo "$out" | awk '{print $2}')"
		_n=$((_n + 1))
	done
	ms=$(printf '%s' "$_times" | grep -v '^$' | awk '{printf "%.1f\n", $1*1000}' | median)
	by=$(printf '%s' "$_bytes" | grep -v '^$' | median)
	echo "$ms $by"
}

printf '\n%-30s %10s %12s %10s %12s %8s\n' 接口 旧延迟ms 旧字节 新延迟ms 新字节 加速
echo "--------------------------------------------------------------------------------------------"
for path in \
	/library.json \
	/cgi-ts/auth?action=status \
	/cgi-ts/progress \
	/cgi-ts/meta \
	/cgi-ts/collections \
	/cgi-ts/pausemarks \
	/cgi-ts/layout \
	/cgi-ts/sync
do
	old=$(measure "http://127.0.0.1:$OLD_PORT$path")
	new=$(measure "http://127.0.0.1:$NEW_PORT$path")
	newgz=$(measure "http://127.0.0.1:$NEW_PORT$path" -H "Accept-Encoding: gzip")

	oms=$(echo "$old" | awk '{print $1}')
	oby=$(echo "$old" | awk '{print $2}')
	nms=$(echo "$new" | awk '{print $1}')
	nby=$(echo "$new" | awk '{print $2}')
	gms=$(echo "$newgz" | awk '{print $1}')
	gby=$(echo "$newgz" | awk '{print $2}')

	speed=$(awk -v a="$oms" -v b="$nms" 'BEGIN{if(b<=0){print "-"}else{printf "%.1fx", a/b}}')
	printf '%-30s %10s %12s %10s %12s %8s\n' "$path" "$oms" "$oby" "$nms" "$nby" "$speed"
	printf '%-30s %10s %12s %10s %12s %8s\n' "  ↳ 新服务 + gzip" "" "" "$gms" "$gby" ""
done

# 新接口：不含封面字节的 meta v2 与首屏 bootstrap（旧实现没有对应接口）
for path in "/cgi-ts/meta?format=2" "/cgi-ts/bootstrap"; do
	new=$(measure "http://127.0.0.1:$NEW_PORT$path")
	newgz=$(measure "http://127.0.0.1:$NEW_PORT$path" -H "Accept-Encoding: gzip")
	printf '%-30s %10s %12s %10s %12s %8s\n' "$path（仅新）" "-" "-" \
		"$(echo "$new" | awk '{print $1}')" "$(echo "$new" | awk '{print $2}')" "-"
	printf '%-30s %10s %12s %10s %12s %8s\n' "  ↳ + gzip" "" "" \
		"$(echo "$newgz" | awk '{print $1}')" "$(echo "$newgz" | awk '{print $2}')" ""
done

# ---- 时长 ----
if command -v perl >/dev/null 2>&1; then
	printf '\n== 时长（durtest，30 章）==\n'
	rm -rf "$DATA/durations"
	t0=$(now_ms)
	perl "$ROOT/openwrt/files/usr/lib/tingshu/durations.pl" --books "$BOOKS" --rel durtest > "$WORK/dur-old.json" 2>/dev/null || true
	t1=$(now_ms)
	echo "旧 durations.pl（无缓存，进程内算完）：$(( t1 - t0 )) ms"

	t0=$(now_ms)
	curl -fsS -m 60 -o "$WORK/dur-new-cold.json" -H "$COOKIE" "http://127.0.0.1:$NEW_PORT/cgi-ts/durations?b=durtest" || true
	t1=$(now_ms)
	echo "新服务冷算（HTTP 往返 + 算 + 落盘）：$(( t1 - t0 )) ms"

	warm=$(measure "http://127.0.0.1:$NEW_PORT/cgi-ts/durations?b=durtest")
	echo "新服务命中缓存（中位，含 curl 启动开销）：$(echo "$warm" | awk '{print $1}') ms / $(echo "$warm" | awk '{print $2}') 字节"

	if [ -s "$WORK/dur-old.json" ] && [ -s "$WORK/dur-new-cold.json" ]; then
		python3 - "$WORK/dur-old.json" "$WORK/dur-new-cold.json" <<'PY'
import json, sys
old = json.load(open(sys.argv[1]))
new = json.load(open(sys.argv[2]))["items"]
bad = [(k, v, new.get(k)) for k, v in old.items() if k not in new or abs(float(new[k]) - float(v)) > 0.02]
print(f"时长一致性：旧 {len(old)} 条 / 新 {len(new)} 条，不一致 {len(bad)} 条")
for item in bad[:5]:
    print("  ", item)
PY
	fi
fi

echo
echo "== 汇总 =="
echo "旧扫描（同步阻塞启动）：${OLD_SCAN_MS} ms；新扫描在后台跑，端口立即可用"
echo "旧实现每请求 fork 一套 shell 进程树；新实现单进程常驻 + 内存态 + gzip/ETag"
