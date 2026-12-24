#!/usr/bin/env python3
# -*- coding: utf-8 -*-
"""把 openwrt/ 目录下的文件打成一个可以 opkg install 的 .ipk。

ipk = ar/gzip 归档，里面依次是：
    debian-binary     ("2.0\\n")
    control.tar.gz    (./control  ./conffiles  ./postinst  ./prerm)
    data.tar.gz       (实际安装的文件树)

用法：
    python build_ipk.py                          # 纯旧 CGI 包（Architecture: all）
    python build_ipk.py --version 1.5.0
    python build_ipk.py --out-dir dist
    python build_ipk.py --server-arch mipsel_24kc   # 用本机 go 交叉编译新服务并打进包
    python build_ipk.py --server-bin dist/bin/mipsel_24kc/tingshu-server --arch mipsel_24kc

带 --server-arch / --server-bin 时，包里会多一个 /usr/bin/tingshu-server，
Architecture 也会变成对应架构（不再是 all）。init.d 检测到它就自动切到新服务，
没装二进制时仍然走旧的 uhttpd + shell CGI。

产物：dist/luci-app-tingshu_<ver>-<release>_<arch>.ipk
"""

from __future__ import annotations

import argparse
import gzip
import hashlib
import io
import os
import re
import subprocess
import sys
import tarfile
import time
from pathlib import Path

BASE = Path(__file__).resolve().parent
PKG_SRC = BASE / "openwrt"
DIST = BASE / "dist"

NAME = "luci-app-tingshu"
RELEASE = "1"
ARCH = "all"

# 仓库根目录的网页文件 -> 包内 usr/share/tingshu/www
WEB_FILES = ("index.html", "styles.css", "app.js", "icon.svg", "manifest.webmanifest")

# 源目录 -> 安装前缀
SOURCES = (
    (PKG_SRC / "files", ""),
    (PKG_SRC / "root", ""),
    (PKG_SRC / "src" / "www", "usr/share/tingshu/www"),
    (PKG_SRC / "htdocs", "www"),
)

CONFFILES = ("/etc/config/tingshu",)

EXEC_PREFIXES = ("etc/init.d/", "etc/uci-defaults/")

SERVER_DEST = "usr/bin/tingshu-server"

# OpenWrt 包架构 -> Go 交叉编译环境
GO_ARCH_MAP: dict[str, dict[str, str]] = {
    "x86_64": {"GOARCH": "amd64"},
    "x86": {"GOARCH": "386"},
    "aarch64": {"GOARCH": "arm64"},
    "arm_cortex-a5": {"GOARCH": "arm", "GOARM": "5"},
    "arm_arm1176": {"GOARCH": "arm", "GOARM": "5"},
    "arm_arm926": {"GOARCH": "arm", "GOARM": "5"},
    "arm_cortex-a7": {"GOARCH": "arm", "GOARM": "7"},
    "arm_cortex-a8": {"GOARCH": "arm", "GOARM": "7"},
    "arm_cortex-a9": {"GOARCH": "arm", "GOARM": "7"},
    "arm_cortex-a17": {"GOARCH": "arm", "GOARM": "7"},
    "arm_mpcore": {"GOARCH": "arm", "GOARM": "7"},
    "arm": {"GOARCH": "arm", "GOARM": "7"},
    "mipsel_74kc": {"GOARCH": "mipsle", "GOMIPS": "hardfloat"},
    "mipsel": {"GOARCH": "mipsle", "GOMIPS": "softfloat"},
    "mips": {"GOARCH": "mips", "GOMIPS": "softfloat"},
    "riscv64": {"GOARCH": "riscv64"},
}


def go_env_for(arch: str) -> dict[str, str]:
    """把 OpenWrt 架构名映射成 Go 的交叉编译环境变量。"""
    if arch in GO_ARCH_MAP:
        return GO_ARCH_MAP[arch]
    # 退化为最长前缀匹配：arm_cortex-a7_neon -> arm_cortex-a7
    for key in sorted(GO_ARCH_MAP, key=len, reverse=True):
        if arch.startswith(key):
            return GO_ARCH_MAP[key]
    raise SystemExit(f"不认识的架构: {arch}（可手工用 --server-bin 传预编译二进制）")


def build_server(arch: str, out_dir: Path) -> Path:
    """用本机 go 交叉编译 tingshu-server。"""
    env = dict(os.environ)
    env.update(go_env_for(arch))
    env["CGO_ENABLED"] = "0"
    env["GOOS"] = "linux"

    target_dir = out_dir / "bin" / arch
    target_dir.mkdir(parents=True, exist_ok=True)
    binary = target_dir / "tingshu-server"

    print(f"  编译 tingshu-server（{arch} -> {' '.join(f'{k}={v}' for k, v in go_env_for(arch).items())}）")
    subprocess.run(
        ["go", "build", "-trimpath", "-ldflags", "-s -w", "-o", str(binary), "./cmd/tingshu-server"],
        cwd=str(BASE / "server"),
        env=env,
        check=True,
    )
    return binary


def read_app_version(default: str = "0.0.0") -> str:
    """从 app.js 里读出 APP_VERSION，保证网页与 ipk 版本一致。"""
    app_js = BASE / "app.js"
    try:
        text = app_js.read_text(encoding="utf-8")
    except OSError:
        return default
    match = re.search(r"APP_VERSION\s*=\s*'([^']+)'", text)
    return match.group(1) if match else default


def is_executable(dest: str) -> bool:
    """安装后需要 +x 的文件：启动脚本、uci-defaults、书库脚本、CGI 与新服务二进制。"""
    if dest.startswith(EXEC_PREFIXES):
        return True
    if dest.startswith("usr/lib/tingshu/"):
        return dest.endswith(".sh") or "/api/" in dest
    if dest == SERVER_DEST:
        return True
    return False


def sync_web() -> None:
    """把仓库根目录的网页文件同步进包里，保证 ipk 里永远是最新版本。"""
    dst_dir = PKG_SRC / "src" / "www"
    dst_dir.mkdir(parents=True, exist_ok=True)
    for name in WEB_FILES:
        src = BASE / name
        if src.is_file():
            (dst_dir / name).write_bytes(src.read_bytes())


def collect_files() -> dict[str, Path]:
    """扫描所有源目录，返回 {安装路径: 本地路径}。"""
    files: dict[str, Path] = {}
    for src_dir, prefix in SOURCES:
        if not src_dir.is_dir():
            sys.exit(f"缺少目录: {src_dir}")
        for path in sorted(src_dir.rglob("*")):
            if not path.is_file():
                continue
            rel = path.relative_to(src_dir).as_posix()
            dest = f"{prefix}/{rel}".lstrip("/") if prefix else rel
            files[dest] = path
    return files


def _tarinfo(name: str, mode: int, mtime: int, size: int = 0, is_dir: bool = False) -> tarfile.TarInfo:
    info = tarfile.TarInfo(name)
    info.size = size
    info.mode = mode
    info.mtime = mtime
    info.uid = info.gid = 0
    info.uname = info.gname = "root"
    if is_dir:
        info.type = tarfile.DIRTYPE
    return info


def make_tar_gz(build) -> bytes:
    buf = io.BytesIO()
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.GNU_FORMAT) as tar:
        build(tar)
    out = io.BytesIO()
    with gzip.GzipFile(fileobj=out, mode="wb", mtime=0) as gz:
        gz.write(buf.getvalue())
    return out.getvalue()


def make_ipk(control_tgz: bytes, data_tgz: bytes) -> bytes:
    """外层：gzip(tar)，成员顺序与官方 24.10 包一致。"""
    buf = io.BytesIO()
    mtime = int(time.time())
    with tarfile.open(fileobj=buf, mode="w", format=tarfile.GNU_FORMAT) as tar:
        for name, blob in (
            ("./debian-binary", b"2.0\n"),
            ("./data.tar.gz", data_tgz),
            ("./control.tar.gz", control_tgz),
        ):
            tar.addfile(_tarinfo(name, 0o644, mtime, len(blob)), io.BytesIO(blob))
    out = io.BytesIO()
    with gzip.GzipFile(fileobj=out, mode="wb", mtime=0) as gz:
        gz.write(buf.getvalue())
    return out.getvalue()


def build_control_tgz(version: str, release: str, installed_kb: int, arch: str = ARCH) -> bytes:
    control = (
        f"Package: {NAME}\n"
        f"Version: {version}-{release}\n"
        "Depends: uhttpd, luci-base\n"
        f"Source: package/{NAME}\n"
        f"SourceName: {NAME}\n"
        "License: MIT\n"
        "Section: luci\n"
        "Priority: optional\n"
        f"Architecture: {arch}\n"
        f"Installed-Size: {installed_kb}\n"
        "Maintainer: tingshu\n"
        "Description: 听书 - 局域网有声书书架\n"
        " 把路由器上的有声书目录做成网页书架，支持断点记忆、倍速、定时关闭、合集。\n"
        " 手机/电脑在局域网里用浏览器打开即可，包含 LuCI 管理页面。\n"
    ).encode("utf-8")
    conffiles = ("\n".join(CONFFILES) + "\n").encode("utf-8")

    def build(tar: tarfile.TarFile) -> None:
        mtime = int(time.time())
        tar.addfile(_tarinfo(".", 0o755, mtime, is_dir=True))
        tar.addfile(_tarinfo("./control", 0o644, mtime, len(control)), io.BytesIO(control))
        tar.addfile(_tarinfo("./conffiles", 0o644, mtime, len(conffiles)), io.BytesIO(conffiles))
        # 安装/卸载钩子：启用并启动服务，卸载时停掉
        for hook in ("postinst", "prerm"):
            path = PKG_SRC / hook
            if path.is_file():
                blob = path.read_bytes()
                tar.addfile(_tarinfo(f"./{hook}", 0o755, mtime, len(blob)), io.BytesIO(blob))

    return make_tar_gz(build)


def build_data_tgz(files: dict[str, Path]) -> tuple[bytes, int, int]:
    """返回 (data.tar.gz, 未压缩字节数, 需要修 CRLF 的文件数)。"""
    mtime = int(time.time())
    total = 0
    crlf_fixed = 0
    dirs: set[str] = set()
    for dest in files:
        parts = dest.split("/")[:-1]
        for i in range(1, len(parts) + 1):
            dirs.add("/".join(parts[:i]))

    def build(tar: tarfile.TarFile) -> None:
        nonlocal total, crlf_fixed
        for d in sorted(dirs):
            tar.addfile(_tarinfo(f"./{d}", 0o755, mtime, is_dir=True))
        for dest in sorted(files):
            data = files[dest].read_bytes()
            # 从 Windows 复制过来时可能带 CRLF，shebang 会被 "\r" 破坏
            if b"\r\n" in data and b"\x00" not in data:
                print(f"  ! 修正 CRLF 换行: {dest}")
                data = data.replace(b"\r\n", b"\n")
                crlf_fixed += 1
            total += len(data)
            mode = 0o755 if is_executable(dest) else 0o644
            tar.addfile(_tarinfo(f"./{dest}", mode, mtime, len(data)), io.BytesIO(data))

    return make_tar_gz(build), total, crlf_fixed


def parse_args(argv: list[str]) -> argparse.Namespace:
    parser = argparse.ArgumentParser(description="把 openwrt/ 打成 luci-app-tingshu 的 ipk")
    parser.add_argument("--version", default=None, help="包版本号，默认读 app.js 里的 APP_VERSION")
    parser.add_argument("--release", default=RELEASE, help=f"包修订号，默认 {RELEASE}")
    parser.add_argument("--out-dir", default=str(DIST), help="输出目录，默认 dist/")
    parser.add_argument("--quiet", action="store_true", help="只打印结果，不列出每个文件")
    parser.add_argument("--server-arch", default=None,
                        help="用本机 go 交叉编译新服务并打进包（OpenWrt 架构名，如 mipsel_24kc）")
    parser.add_argument("--server-bin", default=None,
                        help="直接使用已编译好的 tingshu-server 二进制")
    parser.add_argument("--arch", default=None,
                        help="ipk 的 Architecture；带新服务时默认取服务架构，否则 all")
    return parser.parse_args(argv)


def main(argv: list[str]) -> int:
    args = parse_args(argv)
    version = args.version or read_app_version()
    # 相对路径要转成绝对路径：交叉编译在 server/ 目录下执行，
    # 相对 out_dir 会落到 server/ 里而不是仓库根目录。
    out_dir = Path(args.out_dir).resolve()

    sync_web()
    files = collect_files()
    if not files:
        sys.exit("没有可打包的文件")

    arch = args.arch or ARCH
    server_bin: Path | None = None
    if args.server_bin:
        server_bin = Path(args.server_bin)
        if not server_bin.is_file():
            sys.exit(f"找不到二进制: {server_bin}")
        arch = args.arch or args.server_arch or ARCH
    elif args.server_arch:
        server_bin = build_server(args.server_arch, out_dir)
        arch = args.arch or args.server_arch

    if server_bin is not None:
        files[SERVER_DEST] = server_bin

    installed_kb = max(1, round((sum(p.stat().st_size for p in files.values()) + 4096) / 1024))
    control_tgz = build_control_tgz(version, args.release, installed_kb, arch)
    data_tgz, total, crlf_fixed = build_data_tgz(files)
    ipk = make_ipk(control_tgz, data_tgz)

    out_dir.mkdir(parents=True, exist_ok=True)
    out = out_dir / f"{NAME}_{version}-{args.release}_{arch}.ipk"
    out.write_bytes(ipk)

    print(f"打包完成: {out}")
    if server_bin is not None:
        print(f"  含新服务二进制: {server_bin}（init.d 检测到后自动启用）")
    else:
        print("  未含 tingshu-server：安装后走旧 uhttpd + shell CGI")
    print(f"  版本 {version}-{args.release}，文件数 {len(files)}，"
          f"未压缩 {total / 1024:.1f} KB，ipk {len(ipk) / 1024:.1f} KB")
    if crlf_fixed:
        print(f"  修正 CRLF 文件 {crlf_fixed} 个")
    print(f"  sha256 {hashlib.sha256(ipk).hexdigest()}")

    if not args.quiet:
        for dest in sorted(files):
            mode = "0755" if is_executable(dest) else "0644"
            print(f"   /{dest:<52} {files[dest].stat().st_size:>6} B  {mode}")
    return 0


if __name__ == "__main__":
    raise SystemExit(main(sys.argv[1:]))
