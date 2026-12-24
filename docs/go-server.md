# 听书服务端（Go 重写版）

> 对应方案：[server-rewrite-plan.md](server-rewrite-plan.md)。本文只讲已经落地的实现：怎么编、怎么跑、和旧 CGI 的关系、性能数据、以及怎么回滚。
> 代码在仓库根目录的 `server/`，是纯标准库实现（无第三方依赖），单进程常驻。

## 1. 它是什么

旧实现是「uhttpd 独立实例 + 每个请求 fork 一套 shell CGI」，数据全靠逐个文件 `cat`/`sed` 拼 JSON。
新实现 `tingshu-server` 是一个常驻进程，自己监听端口，接口路径、字段、磁盘格式都保持不变：

```text
浏览器 / 安卓 App
      │ HTTP :8686
      ▼
tingshu-server（单进程）
  ├─ /            静态文件（直接从 /usr/share/tingshu/www 读，启动时注入版本号）
  ├─ /library.json 内存索引（预压缩 + ETag/304）
  ├─ /media/*     书架目录（Range / If-Modified-Since）
  ├─ /covers/*    自定义封面文件（带版本号可长期缓存）
  └─ /cgi-ts/*    与旧 CGI 同名同字段的接口 + 少量 v2 接口
        │
        ├─ 内存态：账号 / 会话 / 进度 / 合集 / 暂停记录 / 布局 / 元数据
        ├─ 后台扫描器（目录级增量）+ 时长 worker（有界并发）
        └─ 去抖落盘到 /etc/tingshu（磁盘格式与旧实现一致）
```

关键改动（对应方案里的 P0/P1）：

| 问题 | 旧实现 | 新实现 |
|---|---|---|
| 每个请求的固定开销 | fork shell + 十几条 `sed`/`tr`/`cat` 管道；uhttpd 只有 3 个 CGI 槽位 | 单进程内存处理，无 fork、无槽位限制 |
| 首屏传输 | 6 个串行请求，全量、无压缩、`?t=` + `no-store` | 网页端并行拉取；JSON gzip + ETag/304；`library.json` 发预压缩内容 |
| `meta` 里的 base64 封面 | 每次首屏全量传，`sync` 每次还要哈希全部 meta | `sync` 改用版本指纹（不再哈希）；新增 `meta?format=2`（不含封面字节，带 `coverUrl`）与 `/covers/<id>` |
| 时长冷算 | 每个 mp3 固定读 128KB；按书串行，单本 60 秒超时就放弃整轮 | 首读 8KB，找不到再扩到 32KB/128KB；有界并发；按需优先；单文件超时保护 |
| 扫描 | 启动时同步跑，先等书架目录最多 60 秒 | 后台跑；启动先提供上次持久化的索引；目录没就绪时自动补扫；目录级增量缓存 |
| 进度写闪存 | 每 15 秒一次 `tmp + mv` | 内存改 + 去抖落盘（默认 30 秒，退出时刷盘） |
| 备份信息 | `info` 对整个媒体库跑 `du -sk` | 用扫描索引里统计的文件大小之和 |
| 依赖 | 需要 `perl`、`openssl`（但 Makefile 没声明） | 纯 Go 标准库，不需要 perl / openssl |

## 2. 目录结构

```text
server/
  go.mod                      module github.com/LyricsGod/luci-app-tingshu/server（go 1.22，零依赖）
  cmd/tingshu-server/
    main.go                   启动、信号、后台扫描接线
    ctl.go                    本地控制 socket + `ctl` 子命令（LuCI / scanjob.sh 用）
  internal/
    config/                   默认值 < UCI < 环境变量 < 命令行
    auth/                     SHA-512 crypt（与 openssl passwd -6 逐字节一致）+ 会话 + 登录限速
    store/                    内存态 + 去抖落盘（账号/进度/合集/暂停记录/布局/元数据/封面）
    scan/                     后台扫描器、目录级缓存、library.json + gzip + 指纹
    duration/                 mp3/m4a 头解析（移植自 durations.pl）+ 缓存 + 并发 + 预热
    httpapi/                  路由、静态/media/covers、gzip/ETag、全部接口
    fsutil/                   原子写、路径校验、statfs
  scripts/
    build.sh                  按 OpenWrt 架构交叉编译静态二进制
    bench-compare.sh          旧 CGI 与新服务的同数据对比基准
```

## 3. 构建与打包

```sh
# 本机架构
sh server/scripts/build.sh
# 指定 OpenWrt 架构（产物 dist/bin/<架构>/tingshu-server）
sh server/scripts/build.sh mipsel_24kc aarch64_cortex-a53 arm_cortex-a7
sh server/scripts/build.sh --list

# 打 ipk
python3 build_ipk.py                                  # 纯旧 CGI 包（Architecture: all）
python3 build_ipk.py --server-arch mipsel_24kc       # 交叉编译新服务并打进包
python3 build_ipk.py --server-bin dist/bin/mipsel_24kc/tingshu-server --arch mipsel_24kc
```

- 二进制是 `CGO_ENABLED=0` 静态编译，实测体积：amd64 7.6MB、arm64 7.4MB、armv7 7.8MB、mipsle 8.8MB（`-s -w`）。
- SDK 方式：`openwrt/Makefile` 会安装 `openwrt/src/bin/tingshu-server`（如果存在），并整目录安装 `files/usr/lib/tingshu/api/*`。
- 不带二进制的包安装后仍然走旧的 uhttpd + shell CGI；`init.d` 会自动判断。

## 4. 运行与配置

`init.d` 通过 UCI 选项 `server` 决定运行方式（默认 `auto`）：

```sh
uci set tingshu.main.server='go'      # go / legacy / auto
uci commit tingshu
/etc/init.d/tingshu restart
```

| UCI 选项 | 默认 | 说明 |
|---|---|---|
| `enabled` | `1` | 是否启动 |
| `port` | `8686` | 监听端口 |
| `books_dir` | `/mnt/audiobooks` | 书架目录 |
| `server` | `auto` | `go` / `legacy` / `auto`（装了二进制就用 go） |
| `flush_interval` | `30s` | 进度/合集/暂停记录/布局的落盘去抖间隔 |
| `duration_workers` | `3` | 时长计算并发 |
| `scan_workers` | `4` | 扫描时顶层目录并发 |
| `scan_stat_files` | `1` | 扫描时是否 stat 每个文件（体积统计与时长缓存校验需要；网盘上可关） |

命令行参数（`tingshu-server -h`）：`-listen -books -data -users -sessions -meta -durations -index -covers -static -run -legacy-www -ctl -config -session-ttl -flush -duration-workers -scan-workers -duration-wait -stat-files -auth-disabled -version`。
环境变量沿用旧 CGI 的 `TINGSHU_*` 命名（`TINGSHU_BOOKS_DIR`、`TINGSHU_DATA_DIR`、`TINGSHU_USERS_DIR`、`TINGSHU_SESSIONS_DIR`、`TINGSHU_META_DIR`、`TINGSHU_WWW_DIR`、`TINGSHU_AUTH_DISABLED` …），方便并行跑和回归。

控制面（LuCI 用）：`/tmp/tingshu/ctl.sock`（0600），`tingshu-server ctl scan start|stop|status|wait [N]|log [N]`。
`/usr/lib/tingshu/scanjob.sh` 是分发器：新服务在跑就转发给控制 socket，否则退回 `scanjob-legacy.sh`（原来的后台任务脚本，行为不变）。

LuCI 管理页（`openwrt/htdocs/luci-static/resources/view/tingshu/main.js`）已适配：

- 新增「服务端实现」下拉：`auto` / `go` / `legacy`，并显示当前配置、二进制是否存在、控制 socket 是否在响应；
- 新增「写盘间隔」「时长计算并发」「扫描并发」「扫描时统计文件信息」四个高级选项；
- 保留原有的启用/端口/书架目录/扫描/重启；`scanjob.sh` 会自动走新服务或旧脚本。

`test/luci-view-smoke.cjs` 用 mock 的 LuCI 模块验证这些选项、默认值和状态文案（`npm run test:luci`）。

## 5. 接口对照

**完全兼容**（路径、字段、状态码、JSON 结构都一致，已用自动化测试逐个对比）：

`auth`（status/setup/login/logout/password）、`users`、`progress`、`meta`（旧格式）、`collections`、`pausemarks`、`layout`、`sync`、`durations`、`scan`、`manage`（upload/archive/delete/rescan）、`backup`（info/export/import）。

**新增 / 变化**：

| 接口 | 变化 |
|---|---|
| 所有 GET | 带 `ETag`，命中 `If-None-Match` 回 304；超过 512B 的 JSON 自动 gzip；`Cache-Control` 由 `no-store` 改为 `no-cache`（写接口仍是 `no-store`） |
| `/library.json` | 预压缩内容 + ETag；扫描完成才更新 |
| `/covers/<id>[?v=时间戳]` | 新增：自定义封面文件，带 `v` 时 `immutable` |
| `/cgi-ts/meta?format=2` | 新增：不含 `cover` base64，改带 `coverUrl` |
| `POST /cgi-ts/meta?format=2` | 新增写入：只改书名 / 简介 / 配色，**封面保持不变**（`coverAction: "clear"` 时清空）；返回当前 `coverUrl` |
| `PUT /covers/<id>` | 新增写入：管理员上传封面二进制（`Content-Type: image/*`，≤4MB）。服务端写封面文件，并把 base64 同步进旧格式 JSON，老客户端继续能用 |
| `DELETE /covers/<id>` | 新增写入：管理员删除封面 |
| `/cgi-ts/bootstrap` | 新增：一次返回身份、指纹、进度、合集、暂停记录、布局（首屏用） |
| `/cgi-ts/durations?format=2` | 新增：缓存未命中不阻塞，返回 `pending` / `failed` |
| `/cgi-ts/sync` | `lib` / `meta` / `cols` 仍是字符串，但值从「内容 SHA」变成「版本指纹」，只在内容变化时重算 |
| 网页端 | 读：首屏用 `bootstrap`，元数据用 `meta?format=2`，封面直接用 `/covers/<id>`。写：封面用 `PUT /covers/<id>`，文本用 `POST meta?format=2`，改个书名不再重传封面。老服务端没有这些接口时自动退回原来的逐个拉取 + 整包 POST |
| 安卓端 | 读：元数据用 `meta?format=2`，封面按 `/covers/<id>` 下载进本地封面库（沿用现有 `coverFile` 流程，离线行为不变）。写：按 `KEEP` / `SET` / `CLEAR` 意图走 v2（封面 `PUT /covers`、文本 `POST meta?format=2`）。老服务端自动退回旧格式 |
| 登录失败 | 不再 `sleep 1` 占住 CGI 槽位，改成内存限速（同一用户+IP 每分钟 5 次，超了回 429） |
| 备份 `info` | `media` 体积来自扫描统计；还没扫过就回 `mediaPending: true` 并顺手触发一次后台扫描 |

## 6. 实测数据

`sh server/scripts/bench-compare.sh`（旧 uhttpd + shell CGI vs 新服务，同一份合成数据、同一个会话 cookie）：

环境：x86_64 / iStoreOS / NVMe，合成数据 120 本 × 60 章 + 1 本时长测试书（121 本 / 7230 章）、100 份带封面的元数据（约 4MB）、300 条进度；11 次取中位数。

| 接口 | 旧延迟 | 旧字节 | 新延迟 | 新字节 | 新 + gzip |
|---|---|---|---|---|---|
| `/library.json` | 0.4 ms | 305 KB | 0.5 ms | 305 KB | 0.4 ms / 31 KB |
| `auth?action=status` | 5.5 ms | 81 | 0.2 ms | 80 | — |
| `progress`（300 本） | 77.4 ms | 25 KB | 0.9 ms | 22 KB | 1.1 ms / 2.4 KB |
| `meta`（旧格式） | 30.8 ms | 4.0 MB | 5.3 ms | 4.0 MB | 6.3 ms / 32 KB |
| `collections` | 4.4 ms | 1.9 KB | 0.3 ms | 1.9 KB | 0.4 ms / 384 B |
| `pausemarks` | 4.9 ms | 7.1 KB | 0.4 ms | 7.1 KB | 0.4 ms / 681 B |
| `layout` | 4.3 ms | 35 | 0.3 ms | 34 | — |
| `sync` | 85.9 ms | 25 KB | 1.0 ms | 22 KB | 1.1 ms / 2.4 KB |
| `meta?format=2`（仅新） | — | — | 0.7 ms | 26 KB | 0.8 ms / 1.9 KB |
| `bootstrap`（仅新） | — | — | 0.7 ms | 32 KB | 0.8 ms / 3.8 KB |

- 扫描：旧 `scan.sh` 166 ms（同步阻塞启动）；新服务 18 ms 且在后台跑，端口立即可用。
- 时长（30 章）：旧 `durations.pl` 25 ms（进程内算完）；新服务冷算 12 ms（含 HTTP 往返 + 落盘），命中缓存 0.4 ms；30 条结果与旧实现逐条一致。
- 这些是本地 NVMe 上的数字。旧实现的 `progress` / `sync` 慢在「300 个文件逐个 `cat`」，在弱 CPU + 闪存 + CIFS 上差距会更大；新实现的差距主要来自网络盘 I/O 本身。

## 7. 数据与回滚

磁盘格式**没有变**，两套实现可以来回切：

- 账号：`/etc/tingshu/users/<用户>/account`（`role/salt/hash/created`，SHA-512 crypt）
- 进度：`/etc/tingshu/users/<用户>/progress/<hex>.json`
- 合集 / 暂停记录 / 布局：`collections.json` / `pausemarks.json` / `layout.json`
- 元数据：`/etc/tingshu/meta/<hex>.json`（仍含 base64 封面，旧接口照常返回）
- 新增：`/etc/tingshu/covers/`（封面文件）、`/etc/tingshu/index/`（索引与目录缓存）、`/etc/tingshu/durations/<md5>.meta.json`（带文件指纹的时长缓存）
- 会话：`/tmp/tingshu-sessions/<token>`，新旧格式相同，重启服务不用重新登录

回滚：`uci set tingshu.main.server='legacy'` 后重启，或者直接装回旧的 all 架构 ipk。
唯一要注意的是**进度落盘是去抖的**（默认 30 秒），断电最多丢一个周期；服务正常退出会刷盘。

## 8. 测试

```sh
cd server
go vet ./...
go test ./...            # 单测 + 与旧 CGI 的逐接口兼容对比 + 与 durations.pl 的逐文件对比
sh scripts/bench-compare.sh   # 性能对比（需要 go / python3 / curl / uhttpd / perl）

cd ..
npm test                 # 网页端冒烟：旧接口 69 项 + v2 接口 22 项（jsdom）
npm run test:e2e         # 端到端：真实 tingshu-server + 真实 app.js（没有 Go 时自动跳过）
```

覆盖内容：

- `internal/auth`：SHA-512 crypt 与 `openssl passwd -6` 交叉验证（含超长、多字节密码）、会话、输入校验。
- `internal/duration`：合成 CBR / Xing / ID3 / m4a（含 64 位 box、伪装成 .mp3 的 m4a）解析；与旧 `durations.pl` 逐文件对比；缓存命中、只重算变化文件、异步 pending、失败计数、旧格式缓存复用、预热。
- `internal/scan`：索引结构、深度上限、NAS 系统目录跳过、符号链接忽略、目录缓存复用、**同一秒内新增文件也能扫到**、持久化索引重启即用、取消。
- `internal/httpapi`：鉴权/限速/改密码、用户管理、进度（校验 + ETag + gzip + 落盘格式）、元数据（旧格式 + v2 + 封面文件 + 权限）、合集/暂停记录（含老数组格式）/布局、sync、bootstrap、时长、扫描、上传（含长度不符）、zip/tar.gz 解压（含路径穿越拒绝）、删除（含软链逃逸）、备份（各模式导出、恢复往返、越界路径/坏包/空包/绝对软链拒绝）、静态资源、library.json、Range、**与旧 CGI 逐接口 JSON 对比**。
- `internal/httpapi/v2write_test.go`：v2 写入（保留封面 / 清空封面 / 新建条目 / 参数校验 / 权限）、`PUT`/`DELETE /covers`（含旧格式同步、非图片类型、空 body、超大、权限）。
- `test/web-smoke.cjs`（旧接口路径，76 项）：确认老服务端下行为不变（bootstrap / format=2 探测失败后自动退回），并且**老服务端保存时仍会把封面 base64 一起带上**。
- `test/web-smoke-v2.cjs`（v2 接口，27 项）：bootstrap 生效、首屏不再逐个拉取、`meta?format=2`、v2 与老格式封面混用、保存只改文字时不碰 `/covers`、放弃封面走 `coverAction=clear`。
- `test/e2e-live.cjs`（端到端，30 项）：真实服务 + 真实 `app.js`，验证封面文件可取、时长可算、bootstrap 结构完整、**网页端保存后服务器上的封面没被抹掉**、`PUT`/`DELETE /covers` 与旧格式同步。
- `android/app/src/test/.../TingshuApiTest.kt`（纯 JVM 单测，新增 7 项）：meta v2 解析 `coverUrl`、v2 能力探测、`KEEP` / `SET` / `CLEAR` 三种写入、老服务端仍走整包 POST、封面字节下载。**本机没有 JDK / Android SDK，这组没跑过**，合并前请跑一次 `./gradlew testDebugUnitTest`。
- 仓库原有的 `test/cgi-smoke.py` 保持通过。

## 9. 已知限制

1. **网络盘卡死**：Go 无法取消阻塞读，超时的解析 goroutine 会挂在那里。实现上做了限制：单文件 5 秒超时、单本书连续卡住 2 个文件就中止本轮并发布已算出的部分结果、连续卡死 2 本书就放弃整轮预热。极端情况下仍可能留下少量挂起 goroutine；实测 Quark 网盘上部分文件会卡在 FUSE 读，整本书算完可能需要几分钟，但客户端能逐步看到已算好的章节。
2. **目录缓存的时间戳粒度**：目录缓存用「纳秒 mtime + ctime」判断，并且对 2 秒内改过的目录不信任缓存；CIFS 这类粗粒度文件系统上仍有极小概率漏掉同一时间戳内的改动，可以把 `scan_stat_files` 打开并定期重扫。
3. **`meta` 磁盘上仍是 base64**：为了兼容旧实现没动存储格式，所以**旧格式**的 `meta` 响应仍然有 4MB 量级（gzip 后约 32KB）。网页端已经改用 `meta?format=2` + `/covers/<id>`，安卓端还在用旧格式。
4. **安卓端已接 v2，但没在本机编译验证**：这台机器没有 JDK / Android SDK，改动只做了人工审查 + 补纯 JVM 单测，没有跑过 Gradle。服务端两种写入都支持，新旧客户端混用没问题。
5. **v2 读写接口是同一个版本一起加的**：网页端用「bootstrap 是否可用」来判断能不能走 v2 写入。如果以后出现「有 bootstrap 但没有 v2 写入」的版本，需要改成显式能力探测，否则 `POST meta?format=2` 会被当成旧接口整包写入（覆盖会被抹掉）。
6. **时长只支持 mp3 / m4a**：与旧实现一致，ogg / flac / wav 仍算不出时长。
7. **符号链接**：`/media` 跟随符号链接（与旧 uhttpd 行为一致）；备份恢复只接受相对且不含 `..` 的链接目标。
8. **网页端「新封面」这条写入分支没有 UI 自动化覆盖**：上传封面要走裁切器（需要真实 canvas），jsdom 跑不了；`PUT /covers` 本身在 Go 单测和端到端里都验证过。
