#!/bin/sh
# 交叉编译 tingshu-server 静态二进制（CGO 关闭，glibc/musl 都能跑）。
#
# 用法：
#   sh server/scripts/build.sh                 # 本机架构
#   sh server/scripts/build.sh x86_64          # 指定 OpenWrt 包架构
#   sh server/scripts/build.sh mipsel_24kc aarch64_cortex-a53 arm_cortex-a7
#   sh server/scripts/build.sh --list          # 列出支持的架构
#
# 产物：dist/bin/<架构>/tingshu-server
# 打包：python3 build_ipk.py --server-arch <架构>

set -eu

ROOT=$(cd "$(dirname "$0")/../.." && pwd)
OUT=${OUT:-$ROOT/dist/bin}

# OpenWrt 包架构 -> Go 目标
goenv() {
	case "$1" in
		x86_64) echo "GOARCH=amd64" ;;
		x86) echo "GOARCH=386" ;;
		aarch64*) echo "GOARCH=arm64" ;;
		arm_cortex-a5*) echo "GOARCH=arm GOARM=5" ;;
		arm_arm1176*|arm_arm926*) echo "GOARCH=arm GOARM=5" ;;
		arm_cortex-a7*|arm_cortex-a8*|arm_cortex-a9*|arm_cortex-a17*|arm_mpcore*) echo "GOARCH=arm GOARM=7" ;;
		arm*) echo "GOARCH=arm GOARM=7" ;;
		mipsel*hardfloat*|mipsel_74kc) echo "GOARCH=mipsle GOMIPS=hardfloat" ;;
		mipsel*) echo "GOARCH=mipsle GOMIPS=softfloat" ;;
		mips*hardfloat*) echo "GOARCH=mips GOMIPS=hardfloat" ;;
		mips*) echo "GOARCH=mips GOMIPS=softfloat" ;;
		riscv64*) echo "GOARCH=riscv64" ;;
		*) echo "" ;;
	esac
}

if [ "${1:-}" = "--list" ]; then
	cat <<'EOF'
x86_64
x86
aarch64_cortex-a53 / aarch64_generic
arm_cortex-a7 / arm_cortex-a9 / arm_cortex-a17 / arm_mpcore
arm_cortex-a5 / arm_arm1176jzf-s
mipsel_24kc（softfloat）/ mipsel_74kc（hardfloat）
mips_24kc（softfloat）
riscv64_generic
EOF
	exit 0
fi

if [ $# -eq 0 ]; then
	set -- "host"
fi

for arch in "$@"; do
	if [ "$arch" = "host" ]; then
		env_vars="GOARCH=$(cd "$ROOT/server" && go env GOARCH)"
	else
		env_vars=$(goenv "$arch")
		if [ -z "$env_vars" ]; then
			echo "不认识的架构：$arch（用 --list 看支持列表）" >&2
			exit 1
		fi
	fi

	mkdir -p "$OUT/$arch"
	# shellcheck disable=SC2086
	(cd "$ROOT/server" && env CGO_ENABLED=0 GOOS=linux $env_vars \
		go build -trimpath -ldflags "-s -w" -o "$OUT/$arch/tingshu-server" ./cmd/tingshu-server)

	size=$(wc -c < "$OUT/$arch/tingshu-server" | tr -d ' ')
	echo "ok  $arch  $OUT/$arch/tingshu-server  ${size} 字节  ($env_vars)"
done
