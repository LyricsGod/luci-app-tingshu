# 听书服务器端性能分析与重写方案

> 分析对象：`openwrt/files/usr/lib/tingshu/` 下的 CGI、扫描与时长解析，`openwrt/files/etc/init.d/tingshu`，以及网页端/安卓端对这些接口的调用方式。
> 目标：在不破坏现有网页端、安卓端和 LuCI 用法的前提下，降低接口延迟、缩短首屏时间、减少扫描/时长冷路径耗时，并降低对闪存和外部命令的依赖。

> **实施进展**：Phase 1 的思路已经按 Phase 2/3 的形态落地为 `server/` 下的 Go 服务，
> 实现说明、接口对照、实测数据与回滚方式见 [go-server.md](go-server.md)。本文保留为原始分析与设计依据。

## 0. 结论

当前服务器端慢，主要不是 JSON 解析或 awk 本身慢，而是三类问题叠加：

1. **每个 API 请求都重新启动一套 shell CGI 进程树**：会话解析、参数解析、响应头、文件循环都靠 `sed`/`tr`/`cat`/`date` 等外部命令完成，请求越频繁，fork/exec 和管道开销越明显。
2. **首屏请求串行且全量传输**：网页端依次拉 `library.json`、进度、合集、`meta`、暂停记录；`meta` 里每本书都带 base64 封面，且请求带 `?t=时间戳` + `no-store`，浏览器缓存完全用不上，也没有 gzip/ETag/304。
3. **扫描和时长是网络盘上的冷路径**：服务启动时同步扫描（还要先等书架目录最多 60 秒）；`durations.pl` 对每个 MP3 读 128KB 才找首帧；时长预热按书串行，单本超过 60 秒就杀进程并放弃整轮。

推荐的重写方向不是继续堆 shell 优化，而是：**把热数据放进常驻进程内存，磁盘格式保持兼容；扫描/时长放后台 worker；HTTP 层补上 gzip、ETag/304、Range；客户端改成增量/并行拉取。** 设备资源允许时用 Go 单进程服务，资源特别紧张时用 C 或 ucode 常驻服务，架构和接口设计不变。

如果只能先做短期优化，优先做这 6 件事：

1. 把 `meta` 里的封面拆成独立静态文件，`meta` JSON 只留小字段；
2. 网页端首屏改为并行请求 + 使用 `/cgi-ts/sync` 的指纹，去掉 `?t=` + `no-store`；
3. `backup?action=info` 不再对媒体库执行 `du -sk`；
4. `durations.pl` 首次只读 4–8KB，不再每个 MP3 读 128KB；预热改为有界并发；
5. 给 uhttpd 的独立实例加 `-n`，避免 3 个 CGI 槽位被慢请求占满；
6. 进度/暂停记录写盘去抖，减少对 overlay 闪存的频繁写入。

---

## 1. 现状结构

### 1.1 运行结构

```text
浏览器 / 安卓 App
      │ HTTP :8686
      ▼
uhttpd 独立实例（init.d 启动）
  ├─ 静态文件：/tmp/tingshu/www（每次启动从 /usr/share/tingshu/www 复制）
  ├─ /media  → 书架目录（软链）
  └─ /cgi-ts/* → /usr/lib/tingshu/api/*（每个请求一个 shell CGI 进程）
                       │
                       ├─ auth.sh / http.sh：会话、参数、响应头
                       ├─ /etc/tingshu/users/<用户>/…：账号、进度、合集、暂停记录
                       ├─ /etc/tingshu/meta/*.json：书名、简介、封面 base64
                       └─ /etc/tingshu/durations/*.json：每章时长缓存
```

扫描由 `/usr/lib/tingshu/scan.sh` 完成，生成 `/tmp/tingshu/www/library.json`；LuCI 通过 `scanjob.sh` 启动后台扫描任务。时长由 `durations.pl` 按书计算，`scan.sh` 在扫描结束后后台预热。

### 1.2 一次网页首屏的请求链

网页端 `afterAuth()` 里是**串行**的：

1. `GET cgi-ts/auth?action=status`
2. `GET library.json?t=...`（`cache: 'no-store'`）
3. `GET cgi-ts/progress?t=...`
4. `GET cgi-ts/collections?t=...`
5. `GET cgi-ts/meta?t=...`（包含所有书的 base64 封面）
6. `GET cgi-ts/pausemarks?t=...`

对应代码见 [`app.js`](../app.js#L5576-L5586) 和 [`loadServerLibrary`](../app.js#L891-L902)。安卓端有 `/cgi-ts/sync` 指纹接口，但网页端没有使用；而且 `sync` 自己每次都要重新计算 `library.json` 和全部 `meta` 的 SHA-256。

### 1.3 关键代码位置

| 位置 | 现状 | 影响 |
|---|---|---|
| [`init.d/tingshu`](../openwrt/files/etc/init.d/tingshu#L46) | `prepare_www` 里同步跑 `scan.sh`，启动 uhttpd 前先等书架目录最多 60 秒 | 重启后 8686 端口迟迟不可用 |
| [`api/meta`](../openwrt/files/usr/lib/tingshu/api/meta#L59-L69) | 遍历 `meta/*.json`，逐个 `cat`；每个 JSON 含 base64 封面 | 首屏大流量；文件多时大量 open/read |
| [`api/sync`](../openwrt/files/usr/lib/tingshu/api/sync#L25-L36) | 每次请求对 `library.json`、全部 `meta` 做 `sha256sum` | 每次同步都读并哈希全量数据 |
| [`api/progress`](../openwrt/files/usr/lib/tingshu/api/progress#L62-L70) | GET 遍历所有进度文件，逐个 `cat` | 进度文件越多越慢 |
| [`api/durations`](../openwrt/files/usr/lib/tingshu/api/durations#L47-L48) | 同步调用 `durations.pl`，缓存未命中时阻塞计算 | 冷书可能撞上 60 秒 CGI 超时 |
| [`durations.pl`](../openwrt/files/usr/lib/tingshu/durations.pl#L129) | 每个 MP3 读 131072 字节找首帧 | 11834 章全量预热约读 1.5GB（按满读估算） |
| [`scan.sh`](../openwrt/files/usr/lib/tingshu/scan.sh#L106-L120) | 时长预热按书串行，单本 `WARM_MAX=60` 秒，卡住就 `break` | 书多或网盘慢时很多书长期没有缓存 |
| [`scan.sh`](../openwrt/files/usr/lib/tingshu/scan.sh#L251) | 用 `sed`/`tr` 在 shell 变量里拼整个 `library.json` | 大书库有额外内存与管道开销 |
| [`api/backup`](../openwrt/files/usr/lib/tingshu/api/backup#L62) | `kb_of` 对媒体库执行 `du -sk`；`info` 无条件调用 | 35GB/网盘上管理页可能卡几分钟 |
| [`auth.sh`](../openwrt/files/usr/lib/tingshu/auth.sh#L28) | 每次请求都 `mkdir -p`、`chmod`，会话用多次 `sed` 读取 | 每个 API 都多若干进程/系统调用 |
| [`http.sh`](../openwrt/files/usr/lib/tingshu/http.sh#L65-L71) | `ts_param`、`ts_urldecode` 都是 `tr`/`sed`/`head` 管道 | 一次 POST 解析多个参数就是十几条管道 |
| [`Makefile`](../openwrt/Makefile) | `DEPENDS:=+uhttpd +luci-base`，但代码用到 `perl`、`openssl` | 精简固件上时长返回 501，或建用户/登录失败 |

### 1.4 本地量级参考

在一台 x86 机器上用 BusyBox 和合成数据（300 本进度、120 本 meta、约 350KB 的 `library.json`）直接执行 CGI：

- `progress` GET：约 60–70ms
- `meta` GET：约 30ms
- `sync`：约 60–70ms
- `auth?action=status`：10ms 以内

这只是 x86 上的量级，路由器 CPU 更弱、`/etc` 在闪存、书库在 CIFS/rclone 时会更慢。但它能说明：**即使数据量不大，单个 CGI 请求的固定开销也已经很明显**。

另外，uhttpd 的默认 `max_script_requests` 是 3（源码 `main.c` 中 `conf.max_script_requests = 3`），当前启动命令没有传 `-n`。这意味着最多只有 3 个 CGI 同时在跑；而且默认单个来源最多占 2 个槽位（`max_source_script_requests = (3+1)/2`）。槽位满时请求不会立刻失败，而是进入 `pending_requests` 队列等待。一个冷的 `durations`、一个 `backup?action=info` 的 `du`、再叠加登录失败时的 `sleep 1`，就足以让其他 API 排队。

---

## 2. 瓶颈清单（按影响排序）

### P0-1：`meta` 全量 base64 封面 + `sync` 全量哈希

- `api/meta` 的 GET 把所有 `meta/*.json` 拼成响应；每个 JSON 里有 `cover` 字段，内容是 base64。代码注释也写明「封面以 base64 存进 json」。
- 如果 100 本书、每本封面 200KB，base64 后约 26.7MB；网页端每次首屏都会拉一遍。封面越大、书越多，首屏越慢。
- 安卓端虽然用 `/cgi-ts/sync` 避免了重复下载 `meta`，但 `sync` 每次仍然执行 `cat meta/*.json | sha256sum`。也就是说，**封面体积同样会拖慢每一次 sync 请求**。
- 这不是「JSON 解析慢」，而是数据模型把二进制封面塞进了每次都要读/哈希的 JSON。

**修复方向**：封面单独存文件，`meta` JSON 只保留 `title`/`desc`/`palette`/`coverUrl`/`updatedAt`；`sync` 返回变更版本号，不再每次哈希。旧客户端可以保留 legacy 接口按需拼 base64，但新客户端走新格式。

### P0-2：网页首屏串行、无缓存、无压缩

- `afterAuth()` 依次 `await` 6 个请求，任何一个慢都会阻塞后面的请求。
- 所有请求带 `?t=Date.now()` + `cache: 'no-store'`，浏览器每次刷新都重新下载 `library.json` 和 `meta`。
- 服务端没有给 JSON 做 gzip，也没有给 `library.json`/`meta` 发 ETag 或处理 `If-None-Match`。
- 1MB 的 `library.json` 在局域网里也许还能接受，但叠加上面的 `meta` 封面，首屏就变成几 MB 到几十 MB。

**修复方向**：网页端改为并行拉取或一个 bootstrap 接口；用 `/cgi-ts/sync` 的指纹决定是否下载 `library.json`/`meta`；服务端加 gzip、ETag/304；`library.json` 预压缩；封面走可缓存的静态 URL。

### P0-3：shell CGI 的固定开销 + uhttpd 3 个 CGI 槽位

每个 `/cgi-ts/*` 请求都会：

- 由 uhttpd 启动一个 `/bin/sh`；
- `auth.sh` 在加载时执行 `mkdir -p`、`chmod`；
- 会话 token 解析用 `sed`/`tr`/`head`，会话文件用多次 `sed` 读取，过期判断再调 `date`；
- `ts_param` 每解析一个参数就是一条 `tr | sed | head` 管道；progress POST 有 5 个参数；
- progress/meta GET 对每个文件执行一次 `cat`。

本地 strace 观察一次 `progress` GET 仍有 11 次 `execve`、15 次 `clone/fork`（BusyBox 已经把部分 applet 内联；换成未内联的固件会更多）。路由器上这些固定开销会被放大。

同时 uhttpd 默认只允许 3 个并发 CGI（单来源默认最多 2 个）。慢请求会占住槽位，后续请求进入 pending 队列等待；请求本身不会立刻失败，但延迟会被慢请求放大。

**修复方向**：常驻进程 + 内存态；短期可以先把 uhttpd `-n` 调大（例如 8），但这只是缓解，不能消除 fork 成本。

### P1-1：时长冷路径（读得多、串行、缓存粒度粗）

- `api/durations` 同步调用 `durations.pl`。缓存未命中时，请求会一直等到计算完成，可能撞上 uhttpd 默认 60 秒 CGI 超时；安卓端超时是 30 秒。
- `durations.pl` 的 `mp3_duration` 对每个 MP3 读 128KB 找首帧。按 11834 章估算，全量预热约读 1.5GB；在 CIFS/rclone 上这是主要耗时。
- `scan.sh` 的预热按书串行，每本最多等 60 秒；某本卡住就 `break`，后面的书不再预热。
- 缓存有效性只看书根目录 mtime。书内子目录里的文件新增/删除不会更新根目录 mtime，缓存可能过期；反过来，根目录 mtime 变了就整本重算。
- 好消息：`durations.pl` 实际只解析 mp3 和 m4a 两类，移植到 Go/C 的范围可控。

**修复方向**：首次只读 4–8KB，找不到首帧再扩大；有界并发；目录指纹 + 文件 `(size, mtime)` 缓存；异步计算/预预热；按需优先。

### P1-2：进度频繁写 overlay 闪存

- 网页端播放中最多每 15 秒推一次进度（`PUSH_EVERY = 15000`），POST 落到 `/etc/tingshu/users/<用户>/progress/<id>.json`，每次都是临时文件 + `mv`。
- `/etc` 在 OpenWrt 上通常是 overlay 闪存；每天听几小时就是几百到上千次写入。除了闪存磨损，闪存写入延迟也明显高于内存。
- 暂停记录、合集是整文件覆盖，同样没有去抖。

**修复方向**：内存里保存实时状态，`/tmp` 或内存作为热副本，定时（如 60 秒）或优雅退出时快照到 `/etc`；写盘去抖、合并同一本书的多次更新。断电最多丢最近一个快照周期的进度，对听书场景可接受。

### P1-3：启动时同步扫描，端口迟迟不可用

- `init.d/tingshu` 的 `prepare_www` 先复制静态文件，再同步执行 `scan.sh`，然后才启动 uhttpd。
- 启动前还会等书架目录最多 60 秒（`while [ ! -d "$books_dir" ]`）。
- 历史提交 `c8d2323` 实测扫描 24 秒（14 本、11834 章）。也就是说，路由器重启后，8686 可能要几十秒到几分钟才可用。

**修复方向**：持久化最近一次索引；服务先启动并直接提供旧索引，再后台扫描；书架目录没就绪时用退避重试，不阻塞端口。

### P1-4：`backup?action=info` 对媒体库做 `du -sk`

- `api/backup` 的 `info` 会调用 `kb_of "$BOOKS_DIR"`，内部是 `du -sk`。
- 35GB、文件多、在 CIFS/rclone 上的媒体库，`du` 可能跑几分钟；这期间管理页一直转圈，还会占住一个 CGI 槽位。
- `full_kb` 还把这个结果再加一遍。

**修复方向**：用扫描时已统计的文件大小总和，或 `statfs` 获取文件系统余量；媒体实际占用放后台任务缓存，不要在 `info` 请求里实时 `du`。

### P2：其他值得顺手修的点

- `sync` 每次请求都对 `library.json` 和全部 `meta` 做 SHA-256；改为内容变更时算一次、缓存版本号。
- `scan.sh` 用 `sed | tr | sed` 把整个 `library.json` 拼进 shell 变量，1MB+ 时有额外内存和管道开销。
- `manage?action=archive` 把压缩包上传到 `/tmp`（tmpfs）再解压到 `/tmp`，大包会吃内存；应流式落到书库所在磁盘的临时目录。
- `api/meta` 的 POST 最多 2MB，整个请求体进 shell 变量，再用 `sed` 取 `id`；大封面时慢且占内存。
- 依赖声明不完整：`Makefile` 只写 `uhttpd`/`luci-base`，但代码依赖 `perl` 和 `openssl`。精简固件上会出现「时长接口 501」「创建用户/登录失败」。
- 登录失败时 `sleep 1` 会占住 CGI 槽位；应改为内存限速。
- 扫描没有排除 NAS 系统目录（`@eaDir`、`#recycle`、`__MACOSX` 等），会白白遍历和索引。

---

## 3. 重写目标与约束

### 3.1 必须保持

- `/cgi-ts/*` 的既有路径和 JSON 字段尽量不变，旧网页端和旧安卓端可以继续用。
- `library.json` 的 `{generated, root, error, books:[{id,title,cover,tracks:[{title,path}]}]}` 结构不变。
- 数据目录 `/etc/tingshu`、用户账号文件格式、进度/合集/暂停记录/布局文件格式保持可读；最好保持可写，方便回滚。
- LuCI 的「重新扫描」仍然可用；LuCI 自己的 80/443 uhttpd 不受影响。
- 不引入必须联网的运行时依赖；不要求 perl/openssl。

### 3.2 目标（先在目标设备上测基线，再验证）

| 指标 | 现状 | 目标 |
|---|---|---|
| 首屏接口总延迟 | 6 个串行请求，受 meta 体积影响 | 并行/单次 bootstrap，p95 明显下降 |
| `library.json` 传输 | 1MB+，无压缩、无 304 | gzip 后约为原体积的 1/5–1/10，支持 304 |
| `meta` | 每次全量含封面 | 小 JSON + 可缓存封面文件 |
| `progress` GET | 每文件一次 `cat` | 内存读取，p95 < 50ms（500 本，视设备） |
| `sync` | 每次哈希 library+meta | O(1) 版本号，p95 < 20ms |
| `durations` 命中 | 同步 perl，约 30–90ms+ | 内存命中 < 10ms |
| 扫描 15k 文件 | 启动时同步，CIFS 上 24s+ | 后台增量，不阻塞端口；不慢于现状 |
| 时长预热 11834 章 | 串行、每本 60s 上限 | 有界并发 + 4–8KB 首读，明显缩短 |
| 内存 | shell 进程 | 常驻进程 RSS 控制在 30–50MB 内（Go） |
| 启动可用性 | 等书架目录 + 同步扫描 | 服务立即启动，旧索引可用 |

> 这些数字是验收目标，不是承诺值；必须以目标路由器 + 实际书架目录（本地盘/CIFS/rclone）测得的结果为准。

---

## 4. 推荐架构

### 4.1 选型

| 方案 | 优点 | 缺点 | 适用 |
|---|---|---|---|
| 继续优化 shell | 改动小、风险低 | 固定 fork/管道开销、3 个 CGI 槽位、难做内存缓存/gzip | 只做短期止血 |
| **Go 常驻服务** | 开发快、并发/HTTP/压缩/归档库齐全、单二进制 | 二进制约 6–10MB，RSS 约 20–40MB，需要按架构打包 | **≥128MB RAM、≥16MB 可用闪存，推荐** |
| C + libubox/uloop | 体积小、内存低、贴近 OpenWrt | 开发量大，JSON/扫描/解析都要自己写 | 64MB RAM / 8–16MB flash 的老设备 |
| ucode 常驻 + uhttpd ubus | 体积最小、固件已有解释器 | 生态/库少，扫描和音频头解析写起来费劲 | 极小固件，或只重写热接口 |

**建议**：先用目标设备跑 `free -m`、`df -h /overlay`、`cat /proc/cpuinfo`，再在 Go 和 C/ucode 之间做选择。架构设计（内存态、后台扫描、gzip/ETag、兼容接口）与语言无关，后面换实现不影响接口。

### 4.2 进程与模块

```text
tingshu-server（常驻，监听 :8686）
├─ HTTP
│  ├─ /                 → /usr/share/tingshu/www（直接读，不再复制到 /tmp）
│  ├─ /media/*          → 书架目录（Range、ETag、Last-Modified、sendfile）
│  ├─ /covers/*         → 封面文件（immutable 缓存）
│  └─ /cgi-ts/*         → 兼容 API + v2 API
├─ Store（内存态，RWMutex）
│  ├─ library + 版本号
│  ├─ meta（不含封面字节）+ 封面索引
│  ├─ users / sessions
│  ├─ progress / collections / pausemarks / layout
│  └─ durations 缓存
├─ Scanner goroutine（目录级增量、后台、进度）
├─ Duration workers（有界并发、按需优先）
└─ Persistence writer（去抖、原子写、快照）
```

建议代码结构：

```text
server/
  cmd/tingshu-server/main.go
  internal/httpapi/{auth,library,progress,meta,sync,manage,backup,scan}.go
  internal/store/{state,persist}.go
  internal/scan/{scan,cover}.go
  internal/duration/{mp3,m4a,cache}.go
  internal/auth/{session,crypt}.go
  internal/config/config.go
```

### 4.3 HTTP 热路径

- **静态文件直接读 `/usr/share/tingshu/www`**：不再每次启动复制到 tmpfs，也不需要 `sed` 注入版本号；用构建版本或文件哈希做查询参数即可。
- **`/media/*` 用 `http.ServeContent`/`ServeFile`**：自动支持 Range、HEAD、Last-Modified；音频拖动进度条依赖 Range。
- **gzip**：
  - `library.json` 在扫描生成时同时写一份 `.gz`，请求带 `Accept-Encoding: gzip` 直接发预压缩内容；
  - 动态 JSON（progress/meta/sync）超过 1KB 时压缩；
  - 音频本身已压缩，不要二次压缩。
- **ETag/304**：
  - 每个可变资源维护版本号（内容变更时递增，或变更时算一次哈希）；
  - 响应 `ETag: "<rev>"`，`Cache-Control: no-cache`；收到 `If-None-Match` 匹配时返回 304；
  - 封面用内容哈希或 `updatedAt` 作为 ETag，`Cache-Control: public, max-age=31536000, immutable`。
- **同步接口**：`/cgi-ts/sync` 返回 `library/meta/collections` 的版本号 + 进度；版本号在内容变化时计算并缓存，**绝不在请求里重新哈希**。保留现有字段名（`lib`/`meta`/`cols`）即可兼容安卓端，值可以是版本字符串。
- **首屏**：新增 `GET /cgi-ts/bootstrap`，一次返回认证状态、版本号、进度、合集、暂停记录、布局；`library`/`meta` 可通过版本号判断是否需要再拉。网页端也可以先改成 `Promise.all` 并行拉取。
- **`meta` v2**：`GET /cgi-ts/meta?format=2` 返回小 JSON，封面字段改为 `coverUrl`（指向 `/covers/<id>`）。默认接口保留旧格式，供旧客户端使用；旧格式按需从封面文件拼 base64，不再每次全量读大 JSON。
- **`progress`**：GET 从内存 map 直接编码；POST 解析 form（兼容）或 JSON（v2），更新内存后返回，不等待磁盘；写盘交给去抖器。
- **认证**：会话放内存 map（token → user/role/exp），启动时可选从 `/tmp` 恢复；cookie/Bearer 解析一次；登录失败用内存限速，不再 `sleep`。
- **密码**：保留现有 SHA-512 crypt 哈希格式，用纯 Go 的 SHA-512 crypt 校验（或登录成功后按需升级到 bcrypt/argon2）；不再依赖 `openssl` 命令。
- **uhttpd**：新服务直接监听 8686，不再需要为这个实例启动 uhttpd。LuCI 的 80/443 uhttpd 保留。

### 4.4 持久化

原则：**磁盘格式尽量保持现状，热路径只读内存；写入去抖，崩溃最多丢一个快照周期。**

- **账号**：继续读写 `/etc/tingshu/users/<用户>/account`，格式不变。
- **会话**：内存为主，`/tmp` 文件可选；重启后重新登录可接受。
- **进度**：
  - 启动时把 `/etc/tingshu/users/<用户>/progress/*.json` 读入内存；
  - POST 更新内存并标记 dirty；
  - 每 1–2 秒合并写一次变更的进度文件（或每 60 秒快照整个用户），原子 `tmp + rename`；
  - 可选：实时写 `/tmp` 热副本，定时快照到 `/etc`，降低闪存写次数；
  - 退出/收到 SIGTERM 时 flush。
- **合集/暂停记录/布局**：同样内存 + 去抖；文件格式不变。
- **meta**：
  - 继续保留 `meta/*.json` 作为兼容数据（含 base64 也可以）；
  - 启动时把封面提取到 `/etc/tingshu/covers/<id>.<ext>`（只做一次），内存只保留小字段；
  - v2 返回 `coverUrl`；旧接口按需从文件拼 base64；
  - 管理员改封面时更新旧 JSON + 封面文件。
- **library**：扫描结果写 `/tmp/tingshu/www/library.json`（兼容），同时持久化一份到 `/etc/tingshu/index/library.json`（或类似）用于快速启动；启动先加载旧索引，再后台扫描。
- **durations**：新缓存放内存，并按书持久化；可继续使用 `/etc/tingshu/durations/`，也可放 `/tmp` + 定时快照。缓存键至少包含文件大小和 mtime。
- **不要**把 SQLite 直接放在 `/etc` 上做高频同步写；如果要用 SQLite，放 `/tmp` 并定期备份。以当前数据规模，内存 map + JSON 足够。

### 4.5 扫描器

- **后台运行**：服务启动后立即提供旧索引；扫描在 goroutine 里进行，状态/进度放内存，`/cgi-ts/scan?action=status` 直接返回。
- **目录级增量**：
  - 持久化每个目录的 mtime 和文件列表；
  - 重扫时先只 stat 目录：目录 mtime 没变，就复用该子树的文件列表，不再逐个 `readdir`/`stat` 文件；
  - 目录 mtime 变了，再读取该目录并更新；
  - 网络盘（CIFS/rclone）目录 mtime 可能不可靠，提供开关；异常时回退全量扫描。
  - 注意：构建 `library.json` 本身只需要路径，不需要每个文件的 size/mtime；不要为了增量而给所有文件额外 stat，否则 CIFS 上可能更慢。
- **遍历优化**：跳过 `@eaDir`、`#recycle`、`__MACOSX`、`.DS_Store` 等系统目录/文件；目录读取用有界 worker pool（例如 4）重叠网络延迟，但不要开太大压垮 NAS。
- **索引生成**：内存里按书分组，一次性编码 JSON，原子写 `library.json` 和 `.gz`，更新版本号；不再用 shell 拼 1MB 字符串。
- **封面**：每个书目录只检查候选封面名；可缓存上次结果，目录 mtime 不变就不重复 stat 候选文件。
- **扫描状态**：内存保存 `state/pid/started/phase/books/tracks/error`，保留最近日志环形缓冲；LuCI 的 `scanjob.sh` 改成薄封装（调用服务控制接口/CLI），保持现有调用方式。

### 4.6 时长解析

- 把 `durations.pl` 的 mp3/m4a 逻辑移植到 Go（或 C）：现有实现只支持这两类，范围不大。
- **首读窗口**：MP3 首次只读 4–8KB（跳过 ID3v2 后找首帧和 Xing/Info），找不到再扩到 32KB、128KB；m4a 只读 box 头，按需 seek。
- **缓存**：
  - 目录指纹（目录 mtime 树）+ 文件 `(size, mtime)`；
  - 命中时只 stat 目录，不读音频文件；
  - 文件变化只重算变化的章节；
  - 单本书用 singleflight，避免多个客户端同时触发重复计算。
- **并发**：有界 worker pool（默认 2–4，配置可调），按需请求优先于后台预热；扫描结束后低优先级预热。
- **异步接口**：v2 的 `durations` 支持缓存未命中时立即返回 `pending` + 已算出的部分结果，后台继续算；旧接口保留同步行为但加超时/部分结果，避免 60 秒挂死。网页/安卓端可以轮询或下次打开再取。
- **网络盘卡死**：Go 的阻塞读无法从外部取消 goroutine；对 CIFS/rclone 要限制并发，必要时把单文件解析放到带超时的子进程 helper（同二进制 `duration-worker`），超时杀掉，避免 worker 永久泄漏。

### 4.7 管理接口

- **upload**：从 `r.Body` 流式写书库同盘的临时文件，校验 `Content-Length`，再 `rename`；不在 `/tmp` 中转。
- **archive**：流式落盘到书库同盘临时目录，用 Go `archive/zip`/`archive/tar` 解压，逐条校验路径（拒绝 `..`、绝对路径、符号链接），限制条目数和总大小；解压后再合并到书库。
- **backup**：
  - `info` 用扫描索引里的文件大小总和 + `statfs`，不再 `du`；
  - `export` 用 `archive/tar` + `gzip` 流式写响应，不落盘；
  - `import` 流式落到书库同盘临时文件，校验路径后解压；避免 `/tmp` 内存盘。
- **scanjob.sh**：保留脚本名和 `start/stop/status/wait/log` 子命令，内部改为调用常驻服务（HTTP localhost 或 Unix socket/CLI），LuCI 不需要大改。

### 4.8 安全与正确性

- 所有路径参数做 `filepath.Clean` + 前缀校验，拒绝 `..`、绝对路径、符号链接逃逸；删除/重命名前 `EvalSymlinks` 确认在书库内。
- 上传/解压限制类型、大小、条目数；拒绝 zip 炸弹。
- 不再拼 shell 命令，天然避免命令注入；JSON 用标准库解析，避免 `sed` 解析大 JSON 的脆弱性。
- 登录限速、会话过期、密码哈希保持兼容；cookie 继续 `HttpOnly; SameSite=Lax`。
- 写文件统一 `tmp + fsync? + rename`；对进度/暂停记录可接受不 fsync（性能优先），对账号/配置写后 fsync。

---

## 5. 迁移路线

### Phase 0：基线（0.5–1 天）

在目标路由器上记录：

```sh
free -m
df -h /overlay /tmp
cat /proc/cpuinfo
# 接口延迟与体积
curl -s -o /dev/null -w 'library %{time_total}s %{size_download}B\n' http://127.0.0.1:8686/library.json
curl -s -o /dev/null -w 'meta %{time_total}s %{size_download}B\n' -H "Cookie: tingshu_session=$TOKEN" http://127.0.0.1:8686/cgi-ts/meta
curl -s -o /dev/null -w 'progress %{time_total}s %{size_download}B\n' -H "Cookie: tingshu_session=$TOKEN" http://127.0.0.1:8686/cgi-ts/progress
curl -s -o /dev/null -w 'sync %{time_total}s %{size_download}B\n' -H "Cookie: tingshu_session=$TOKEN" http://127.0.0.1:8686/cgi-ts/sync
# 扫描/预热耗时：看 /tmp/tingshu-scanjob.log 与 logread -t tingshu
```

同时记录 `ps | wc -l`、`top`、闪存写入情况，以及书库实际大小/文件数。**先有基线，再谈提速。**

### Phase 1：不改架构的止血（1–3 天）

1. uhttpd 启动参数加 `-n 8`（或按实测调），观察 CPU；不要盲目加到很大。
2. `backup?action=info` 去掉媒体库 `du`：用扫描统计或后台缓存。
3. `durations.pl` 首读从 128KB 降到 4–8KB，找不到再扩；`scan.sh` 预热改为有界并发（2–4 个），失败不 `break` 整轮。
4. `progress`/`meta` GET 的逐文件 `cat` 改为单进程 `awk`/合并读取，减少循环开销。
5. `auth.sh` 会话改为单行 `read` 解析；`mkdir`/`chmod` 只在目录不存在时执行。
6. 网页端首屏：`Promise.all` 并行拉取；用 `/cgi-ts/sync` 判断是否要拉 `library`/`meta`；去掉 `?t=` + `no-store` 或改成条件请求。
7. 进度写盘去抖（哪怕是 shell 侧先做简单合并），减少闪存写入。

这些改动不改变数据格式，风险低，能立刻改善体验。

### Phase 2：常驻服务 MVP（1–2 周）

- 实现 HTTP 静态 + `/media` + 认证 + progress/meta/collections/pausemarks/layout + sync + library 提供；
- 内存态、版本号、ETag/304、gzip；
- 保持 `/cgi-ts/*` 兼容；数据文件格式不变；
- 先用测试端口（例如 8687）与旧服务并行跑，做对比基准；
- 通过后切换 8686，保留旧 shell 包作为回退。

### Phase 3：扫描/时长/管理接口迁移（1 周）

- Go 扫描器（后台、目录级增量、封面、索引持久化）；
- Go 时长解析（mp3/m4a、首读窗口、并发、缓存）；
- upload/archive/backup 流式化；
- v2 接口与网页/安卓客户端更新（meta v2、bootstrap、durations pending、ETag）；
- LuCI `scanjob.sh` 改为调用新服务。

### Phase 4：打包与收尾（3–5 天）

- 按架构构建静态二进制（如 `mipsle_softfloat`、`mipsel_24kc`、`arm_cortex-a7`、`aarch64_cortex-a53`、`x86_64`），CI 矩阵产出对应 ipk；
- 或者用 OpenWrt SDK 在包内编译（Go 工具链依赖更重，二选一）；
- 迁移脚本/首次启动自动迁移封面；保留旧数据；
- 压测、回滚演练、更新 README/依赖声明。

### 回滚策略

- 旧 shell 包继续保留，随时可降级；
- 新服务优先保持旧磁盘格式（progress 每本 JSON、meta 旧 JSON、collections/pausemarks/layout 不变）；
- 升级前备份 `/etc/tingshu`；降级后旧服务至少能读到最后一次快照；
- 封面拆分为新文件属于附加数据，旧服务仍可读旧 meta JSON。

---

## 6. 验收与测试

### 6.1 功能回归

- 旧网页端 + 旧安卓端连接新服务：登录、书架、进度、合集、暂停记录、元数据、时长、上传/删除/重扫、备份/恢复；
- 新客户端 v2：bootstrap、meta v2、ETag/304、gzip、durations pending；
- 首次安装（无用户、无索引）、空书库、书架目录不存在、CIFS 断连、超大压缩包、路径穿越/符号链接、并发上传。

### 6.2 性能回归

- 单请求：`curl -w` 记录 `time_total`、`size_download`；
- 并发：`ab -n 200 -c 8` 或 `wrk`（在 PC 上压路由器）；
- 首屏：浏览器 DevTools 看请求数、传输量、瀑布图；
- 扫描：记录 `scan` 耗时、`books/tracks`、CPU；对比旧版；
- 时长预热：记录 11834 章总耗时、缓存命中率、失败/超时数；
- 资源：`top`/`ps` 看 RSS、CPU；`df`/overlay 写入量；
- 启动：从 `rc.local`/服务启动到 8686 首次响应的时间。

### 6.3 目标参考

- 首屏不再出现「等 meta 几十秒」；`meta` v2 小 JSON + 封面按需/缓存；
- `library.json` gzip 后体积显著下降，304 命中；
- `sync` 请求不随书库/封面体积线性增长；
- 扫描不再阻塞服务启动；
- 进度写入不再每 15 秒打一次闪存。

---

## 7. 风险与注意事项

| 风险 | 说明 | 缓解 |
|---|---|---|
| Go 体积/内存 | 静态二进制 6–10MB，RSS 20–40MB；8MB flash/64MB RAM 设备可能放不下 | 先测量；小设备改用 C/ucode；`-ldflags="-s -w"`、`GOMEMLIMIT` |
| 网络盘卡死 | Go 阻塞读无法取消 goroutine，CIFS/rclone 读可能 D 状态 | 限制并发；单文件解析放带超时的子进程；失败跳过并记录 |
| 并发压垮 NAS | 扫描/时长并发过高会拖慢路由器或 NAS | worker 数可配，默认 2–4；按需优先于预热 |
| 缓存失效 | 目录 mtime 在部分文件系统不可靠 | 目录级缓存加开关；异常回退全量；关键路径保留校验 |
| 断电丢进度 | 内存 + 定时快照，最多丢一个周期 | 周期可配（30–60 秒）；优雅退出 flush；关键写可 fsync |
| 客户端缓存旧数据 | 浏览器/安卓缓存旧 library/meta | 版本号/ETag 强制失效；更新客户端逻辑；保留旧接口 |
| 打包矩阵 | 多架构二进制/CI 复杂度 | 只覆盖实际使用的架构；或使用 OpenWrt SDK 按目标构建 |
| 回滚 | 新格式旧服务读不了 | 保持旧格式；升级前备份；保留旧包 |

---

## 8. 建议的下一步

1. **先跑 Phase 0 基线**，拿到目标设备的 RAM/flash、接口延迟、meta 体积、扫描/预热耗时；
2. 根据基线决定 Go 还是 C/ucode；
3. 先做 Phase 1 的 6 个止血项，尤其是 `meta` 封面拆分、首屏并行、`backup du`、`durations` 首读窗口；
4. 再做 Phase 2 的常驻服务 MVP，用 8687 端口与旧服务对比；
5. 最后迁移扫描/时长/管理接口和客户端 v2。

一句话总结：**当前瓶颈主要是「每次请求都重新起 shell + 每次首屏都全量传封面 + 网络盘上的冷扫描/时长」，重写的核心是常驻内存、后台 worker、增量/压缩/缓存，而不是把 shell 脚本写得更快。**
