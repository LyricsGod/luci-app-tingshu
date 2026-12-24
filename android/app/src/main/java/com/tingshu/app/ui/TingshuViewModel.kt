package com.tingshu.app.ui

import android.app.Application
import android.app.DownloadManager
import android.content.Context
import android.graphics.Bitmap
import android.graphics.BitmapFactory
import android.net.Uri
import android.os.Bundle
import android.os.Environment
import androidx.documentfile.provider.DocumentFile
import androidx.lifecycle.AndroidViewModel
import androidx.lifecycle.viewModelScope
import androidx.media3.common.MediaItem
import androidx.media3.common.MediaMetadata
import androidx.media3.common.Player
import com.tingshu.app.TingshuApp
import com.tingshu.app.data.ArchiveImporter
import com.tingshu.app.data.AudioCacheStore
import com.tingshu.app.data.Book
import com.tingshu.app.data.ChapterMarks
import com.tingshu.app.data.Collection
import com.tingshu.app.data.CoverIntent
import com.tingshu.app.data.Hex
import com.tingshu.app.data.PauseMark
import com.tingshu.app.data.PauseMarksStore
import com.tingshu.app.data.Progress
import com.tingshu.app.data.ProgressBackup
import com.tingshu.app.data.RemoteProgress
import com.tingshu.app.data.SortMode
import com.tingshu.app.data.ThemeMode
import com.tingshu.app.data.TingshuApi
import com.tingshu.app.data.UploadState
import com.tingshu.app.data.Urls
import com.tingshu.app.data.isUploadable
import com.tingshu.app.data.stripWrapperRoot
import com.tingshu.app.playback.PlaybackController
import com.tingshu.app.playback.PlayerUiState
import com.tingshu.app.playback.Transition
import kotlinx.coroutines.Dispatchers
import kotlinx.coroutines.Job
import kotlinx.coroutines.delay
import kotlinx.coroutines.flow.MutableSharedFlow
import kotlinx.coroutines.flow.MutableStateFlow
import kotlinx.coroutines.flow.StateFlow
import kotlinx.coroutines.flow.asStateFlow
import kotlinx.coroutines.isActive
import kotlinx.coroutines.launch
import kotlinx.coroutines.withContext
import java.io.File
import java.io.IOException
import kotlin.math.max

sealed interface LoadState {
    data object Idle : LoadState
    data object Loading : LoadState
    data object Ready : LoadState
    data class Error(val message: String) : LoadState
}

data class SleepState(
    val active: Boolean = false,
    val endsAt: Long = 0L,
    val minutes: Int = 0,
    val atChapterEnd: Boolean = false,
    val finishCurrentChapter: Boolean = false,
)

/**
 * 整个 App 的状态中枢：书库、进度、合集、暂停记录、播放器、上传、备份。
 */
class TingshuViewModel(application: Application) : AndroidViewModel(application) {

    private val container = (application as TingshuApp).container
    private val api = container.api
    private val prefs = container.prefs
    private val progressStore = container.progressStore
    private val collectionsStore = container.collectionsStore
    private val pauseMarkStore = PauseMarksStore(application)
    private val repository = container.repository
    private val player = container.player
    private val covers = container.covers
    private val cache = container.cache
    private val audioCache = container.audioCache
    private val importer = ArchiveImporter(application)

    val serverUrl = MutableStateFlow(prefs.serverUrl)
    val books = MutableStateFlow<List<Book>>(emptyList())
    val collections = MutableStateFlow(collectionsStore.load())
    val libraryRoot = MutableStateFlow("")
    val loadState = MutableStateFlow<LoadState>(LoadState.Idle)
    val progress = MutableStateFlow<Map<String, Progress>>(progressStore.load())
    val pauseMarks = MutableStateFlow(pauseMarkStore.load())

    /** 暂停记录的删除墓碑：id → 删除时间，推送时带上，另一端才不会把删掉的记录推回来。 */
    private val pmRemoved: MutableMap<String, Long> = pauseMarkStore.loadRemoved().toMutableMap()

    val search = MutableStateFlow("")
    val sort = MutableStateFlow(runCatching { SortMode.valueOf(prefs.sort) }.getOrDefault(SortMode.RECENT))
    val theme = MutableStateFlow(ThemeMode.from(prefs.theme))
    val volume = MutableStateFlow(prefs.volume)

    val connecting = MutableStateFlow(false)
    val connectError = MutableStateFlow<String?>(null)
    val scanning = MutableStateFlow(false)
    val foundServers = MutableStateFlow<List<String>>(emptyList())
    val refreshing = MutableStateFlow(false)
    /** 书籍页下拉刷新的转圈状态 */
    val bookRefreshing = MutableStateFlow(false)
    val rescanning = MutableStateFlow(false)
    val sleep = MutableStateFlow(SleepState())
    val uploadState = MutableStateFlow<UploadState>(UploadState.Idle)
    val backupInfo = MutableStateFlow<TingshuApi.BackupInfo?>(null)
    val backupBusy = MutableStateFlow(false)
    /** 本地缓存占用（字节），设置页显示用 */
    val cacheSize = MutableStateFlow(0L)
    /** 音频媒体缓存占用（字节），与书架缓存分开显示和清理。 */
    val mediaCacheSize = MutableStateFlow(0L)
    val mediaCacheCount = MutableStateFlow(0)
    /** 向后主动预缓存的集数；向前只在已有缓存时保留，不主动下载。 */
    val cacheAhead = MutableStateFlow(prefs.cacheAhead)
    val cacheBack = MutableStateFlow(prefs.cacheBack)

    val needsLogin = MutableStateFlow(prefs.authToken.isBlank())
    val authUser = MutableStateFlow(prefs.authUser)
    val authRole = MutableStateFlow(prefs.authRole)
    val authBusy = MutableStateFlow(false)
    val authError = MutableStateFlow<String?>(null)
    val authConfigured = MutableStateFlow(true)
    val columns = MutableStateFlow(prefs.columns)
    /** 迷你播放器滑入动画时长（毫秒），设置页可调，0 表示不播动画。 */
    val miniAnimMs = MutableStateFlow(prefs.miniAnimMs)
    val users = MutableStateFlow<List<TingshuApi.UserInfo>>(emptyList())
    val usersLoading = MutableStateFlow(false)
    val usersError = MutableStateFlow<String?>(null)

    val isAdmin: Boolean get() = authRole.value == "admin"

    val playerState: StateFlow<PlayerUiState> = player.state
    val messages = MutableSharedFlow<String>(extraBufferCapacity = 8)

    var syncEnabled = false
        private set

    private var reloading = false
    private var lastProgressAt = 0L
    /** 上次向服务器拉进度的时间，用于回前台刷新节流，避免和冷启动的 reload 重复请求。 */
    private var lastPullAt = 0L
    private var wasPlaying = false
    private var pauseMarkGuardUntil = 0L
    private var persistJob: Job? = null
    private var sleepJob: Job? = null
    private var collectionsPushJob: Job? = null
    private var pausePushJob: Job? = null
    private var prefetchJob: Job? = null
    /** 清理媒体缓存后重建播放列表时不要再立刻把缓存填回去。 */
    private var prefetchPaused = false
    private val lastPushAt = HashMap<String, Long>()
    private val lastPushKey = HashMap<String, String>()

    init {
        // 冷启动时 reload 马上就会拉进度；先把节流时钟拨到现在，
        // 让紧随其后的 MainActivity.onStart 跳过，避免两个 progress 请求
        // 在慢速路由器上互相抢带宽（实测各要 12 秒，重复请求更慢）。
        lastPullAt = System.currentTimeMillis()
        viewModelScope.launch { player.state.collect { onPlayerUpdate(it) } }
        viewModelScope.launch { player.transitions.collect { onTransition(it) } }
        player.setVolume(volume.value)
        if (prefs.authToken.isNotBlank() && prefs.serverUrl.isNotBlank()) {
            val base = prefs.serverUrl
            // 首屏不等网络：只读预构建快照把书架画出来（见 loadCachedFirst）。
            // 登录校验和网络刷新完全并行——以前是 authStatus 返回后才 reload，
            // 路由器慢 6 秒，连缓存里的书架都要等 6 秒。
            viewModelScope.launch { loadCachedFirst(base) }
            viewModelScope.launch { reload(initial = true) }
        }
    }

    /* ---------------- 书库 ---------------- */

    /**
     * App 回到前台时只拉进度，不动书架。网页端或其它设备刚听过的书，切回来就能
     * 立刻在「继续收听」上看到新位置，不用等整本书库重新扫描。
     * 冷启动时 init 内的 reload 已经拉过，用 10 秒节流跳过重复请求。
     */
    fun resumeProgress() {
        val base = serverUrl.value.ifBlank { prefs.serverUrl }
        if (base.isBlank()) return
        val now = System.currentTimeMillis()
        if (now - lastPullAt < 10_000L) return
        lastPullAt = now
        viewModelScope.launch { runCatching { pullProgress(base) } }
    }

    /** 书籍页下拉刷新：重新拉这本书的暂停记录和听书进度（继续播放时间）。 */
    fun refreshBookData() {
        val base = serverUrl.value.ifBlank { prefs.serverUrl }
        if (base.isBlank()) return
        if (bookRefreshing.value) return
        viewModelScope.launch {
            bookRefreshing.value = true
            try {
                pullProgress(base)
                if (pullPauseMarks(base)) schedulePushPauseMarks()
            } catch (t: Throwable) {
                if (!isAuthError(t)) messages.tryEmit(humanError(t))
            } finally {
                bookRefreshing.value = false
            }
        }
    }

    /* ---------------- 每章时长（已听 X 小时 / 全书 Y 小时） ---------------- */

    data class BookDurations(
        val bookId: String = "",
        val items: Map<String, Double> = emptyMap(),
    )

    private val _bookDurations = MutableStateFlow(BookDurations())
    val bookDurations: StateFlow<BookDurations> = _bookDurations.asStateFlow()

    /** 打开书籍页时拉一次这本书的章节时长；服务端算好并缓存，失败就静默跳过。 */
    fun loadDurations(book: Book) {
        val base = serverUrl.value.ifBlank { prefs.serverUrl }
        if (base.isBlank()) return
        if (_bookDurations.value.bookId == book.id && _bookDurations.value.items.isNotEmpty()) return
        viewModelScope.launch {
            // 先用本地缓存把「已听/剩余」立刻画出来，再走网络刷新并更新缓存
            val cached = withContext(Dispatchers.IO) {
                runCatching { api.fetchDurations(base, book.folderId, cacheOnly = true) }.getOrNull()
            }
            if (!cached.isNullOrEmpty()) {
                _bookDurations.value = BookDurations(book.id, cached)
            }
            val map = withContext(Dispatchers.IO) {
                runCatching { api.fetchDurations(base, book.folderId) }.getOrNull()
            }
            if (!map.isNullOrEmpty()) {
                _bookDurations.value = BookDurations(book.id, map)
            }
        }
    }

    /** 统计缓存占用，进设置页时调一次。 */
    fun refreshCacheSize() {
        viewModelScope.launch {
            cacheSize.value = withContext(Dispatchers.IO) { cache.sizeBytes() + container.shelf.sizeBytes() }
            mediaCacheSize.value = withContext(Dispatchers.IO) { audioCache.sizeBytes() }
            mediaCacheCount.value = withContext(Dispatchers.IO) { audioCache.count() }
        }
    }

    /**
     * 清空本地缓存：只删磁盘上的副本，不动服务器数据，也不碰收听进度
     * （进度存在独立的 store 里，清缓存不该让用户丢进度）。
     */
    fun clearCache() {
        viewModelScope.launch {
            val freed = withContext(Dispatchers.IO) {
                val n = cache.sizeBytes() + cache.clear()
                container.shelf.clear()
                n
            }
            _bookDurations.value = BookDurations()
            cacheSize.value = withContext(Dispatchers.IO) { cache.sizeBytes() + container.shelf.sizeBytes() }
            messages.tryEmit("已清理缓存 ${formatBytes(freed)}")
        }
    }

    /**
     * 单独清理音频媒体缓存：不动书架缓存、进度和暂停记录。
     * 正在播放时重建一次播放列表，让 ExoPlayer 从被删掉的文件 URI 回退到远程 URL。
     */
    fun clearMediaCache() {
        val state = playerState.value
        val book = state.bookId?.let { id -> books.value.firstOrNull { it.id == id } }
        val wasPlaying = state.isPlaying
        prefetchJob?.cancel()
        viewModelScope.launch {
            val freed = withContext(Dispatchers.IO) { audioCache.clear() }
            mediaCacheSize.value = 0L
            mediaCacheCount.value = 0
            if (book != null) {
                prefetchPaused = true
                playBook(book, startIndex = state.index, positionMs = state.positionMs)
                if (!wasPlaying) player.pause()
                prefetchPaused = false
            }
            messages.tryEmit("已清理媒体缓存 ${formatBytes(freed)}")
        }
    }

    private fun formatBytes(bytes: Long): String = when {
        bytes >= 1024L * 1024L -> "%.1f MB".format(bytes / 1024.0 / 1024.0)
        bytes >= 1024L -> "%.0f KB".format(bytes / 1024.0)
        else -> "$bytes B"
    }

    /**
     * 首屏专用：只读磁盘缓存（书库索引 / 书籍元数据 / 合集），不发起任何网络请求。
     *
     * 刻意不碰收听进度和暂停记录：这两份数据实时性要求高，分别由
     * ProgressStore / PauseMarksStore 独立持久化，必须以服务器为准，
     * 不能拿缓存里的旧位置糊弄用户。
     */
    private suspend fun loadCachedFirst(base: String) {
        if (base.isBlank() || books.value.isNotEmpty()) return
        val cached = withContext(Dispatchers.IO) {
            runCatching { repository.loadShelfCached(base) }.getOrNull()
                ?: runCatching { repository.loadCached(base) }.getOrNull()
        } ?: return
        if (cached.books.isEmpty()) return
        books.value = cached.books
        libraryRoot.value = cached.root
        cached.collections?.let { mergeCollections(it) }
        loadState.value = LoadState.Ready
    }

    fun reload(initial: Boolean = false) {
        val base = serverUrl.value.ifBlank { prefs.serverUrl }
        if (base.isBlank()) {
            loadState.value = LoadState.Idle
            return
        }
        if (reloading) return

        viewModelScope.launch {
            reloading = true
            refreshing.value = true
            // 缓存只负责书架本身：进度和暂停记录一律等网络，绝不拿旧值顶上。
            // 下拉刷新同样走这里，只是缓存已经在了、看起来是瞬间完成。
            if (books.value.isEmpty()) loadCachedFirst(base)
            if (initial || books.value.isEmpty()) loadState.value = LoadState.Loading
            // 增量同步：一个小请求（约 12KB）带回进度 + 三个指纹，优先应用进度，
            // 「继续收听 / 第几章」不用等书库。指纹再交给 repository 决定要不要下载
            // library.json(约 1.7MB) 和 meta(约 1.2MB)。老服务端没有该 CGI 时回退全量。
            // 只先发这一个请求。路由器 uhttpd 并发有限，多个请求同时打过去会排队，
            // 实测 sync 从 45ms 被拖到 20 秒。等它回来再发暂停记录。
            val syncResult = withContext(Dispatchers.IO) {
                runCatching { api.fetchSync(base) }
            }
            val sync = syncResult.getOrNull()
            if (sync != null && sync.progress.isNotEmpty()) {
                mergeRemoteProgress(sync.progress)
            }
            // sync 返回的 401 说明登录态失效，直接进登录页，不用再发后面的请求
            val syncError = syncResult.exceptionOrNull()
            if (syncError != null && isAuthError(syncError)) {
                needsLogin.value = true
                refreshing.value = false
                reloading = false
                return@launch
            }
            // 进度同步不依赖书库请求成功：路由器暂时返回坏 JSON 时，播放位置仍要能推上去
            syncEnabled = true
            val marksJob = launch {
                runCatching { if (pullPauseMarks(base)) schedulePushPauseMarks() }
            }
            try {
                val snapshot = withContext(Dispatchers.IO) { repository.load(base, sync) }
                books.value = snapshot.books
                libraryRoot.value = snapshot.root
                serverUrl.value = base
                prefs.serverUrl = base
                snapshot.collections?.let { mergeCollections(it) }
                loadState.value =
                    if (snapshot.books.isEmpty() && snapshot.error != null) LoadState.Error(snapshot.error)
                    else LoadState.Ready
                // 老服务端没 sync 接口时进度还没回来，这里补一次；有新接口时直接跳过
                if (sync == null) runCatching { pullProgress(base) }
                marksJob.join()
            } catch (t: Throwable) {
                if (isAuthError(t)) {
                    needsLogin.value = true
                } else {
                    val message = humanError(t)
                    if (books.value.isEmpty()) {
                        loadState.value = LoadState.Error(message)
                    } else {
                        messages.tryEmit(message)
                    }
                }
            } finally {
                refreshing.value = false
                reloading = false
            }
        }
    }

    fun connect(input: String) {
        val base = Urls.normalizeServer(input)
        if (base == null) {
            connectError.value = "地址格式不对，例如 192.168.1.1:8686"
            return
        }
        viewModelScope.launch {
            connecting.value = true
            connectError.value = null
            val ok = withContext(Dispatchers.IO) { runCatching { api.probe(base) }.getOrDefault(false) }
            connecting.value = false
            if (!ok) {
                connectError.value = "连不上 $base，确认服务已在路由器上启动"
                return@launch
            }
            prefs.serverUrl = base
            serverUrl.value = base
            // 换服务器后必须用新服务器上的账号重新登录
            prefs.authToken = ""
            prefs.authUser = ""
            prefs.authRole = ""
            authUser.value = ""
            authRole.value = ""
            needsLogin.value = true
        }
    }

    /**
     * 服务器第一次使用时会自动创建管理员；否则走普通登录。
     * 成功后保存 token，后续所有 CGI 请求都会带上 X-Auth-Token。
     */
    fun authenticate(address: String, user: String, password: String) {
        val input = address.trim().ifBlank { prefs.serverUrl }
        val base = Urls.normalizeServer(input)
        if (base == null) {
            authError.value = "地址格式不对，例如 192.168.1.1:8686"
            return
        }
        if (user.isBlank()) {
            authError.value = "请输入用户名"
            return
        }
        if (password.length < 6) {
            authError.value = "密码至少 6 位"
            return
        }
        if (authBusy.value) return

        viewModelScope.launch {
            authBusy.value = true
            authError.value = null
            try {
                val status = withContext(Dispatchers.IO) { api.authStatus(base) }
                authConfigured.value = status.configured
                if (!status.configured && user.length < 1) {
                    authError.value = "请设置管理员用户名"
                    return@launch
                }
                val action = if (status.configured) "login" else "setup"
                val session = withContext(Dispatchers.IO) {
                    api.auth(base, action, user, password)
                }
                val previous = prefs.authUser
                if (previous.isBlank() || previous != session.user) clearUserData()

                prefs.serverUrl = base
                prefs.authToken = session.token
                prefs.authUser = session.user
                prefs.authRole = session.role
                serverUrl.value = base
                authUser.value = session.user
                authRole.value = session.role
                needsLogin.value = false
                connectError.value = null

                loadLayout(base)
                reload(initial = true)
                messages.tryEmit(if (action == "setup") "管理员已创建" else "已登录：${session.user}")
            } catch (t: TingshuApi.ApiException) {
                authError.value = when {
                    t.code == 401 -> "用户名或密码不对"
                    t.code == 403 -> "服务器已经初始化过了"
                    else -> "登录失败（HTTP ${t.code}）"
                }
            } catch (t: Throwable) {
                authError.value = "连不上服务器：${t.message ?: "请检查网络"}"
            } finally {
                authBusy.value = false
            }
        }
    }

    fun logout() {
        val base = serverUrl.value
        viewModelScope.launch {
            if (base.isNotBlank()) {
                withContext(Dispatchers.IO) { runCatching { api.logout(base) } }
            }
            prefs.authToken = ""
            prefs.authUser = ""
            prefs.authRole = ""
            authUser.value = ""
            authRole.value = ""
            needsLogin.value = true
            books.value = emptyList()
            collections.value = emptyList()
            progress.value = emptyMap()
            pauseMarks.value = emptyList()
            loadState.value = LoadState.Idle
            player.stop()
        }
    }

    fun setColumns(value: Int) {
        val next = value.coerceIn(2, 5)
        columns.value = next
        prefs.columns = next
        val base = serverUrl.value
        if (base.isNotBlank()) {
            viewModelScope.launch(Dispatchers.IO) { runCatching { api.pushLayoutColumns(base, next) } }
        }
    }

    fun setMiniAnimMs(value: Int) {
        val next = value.coerceIn(0, 3000)
        miniAnimMs.value = next
        prefs.miniAnimMs = next
    }

    fun setCacheAhead(value: Int) {
        val next = value.coerceIn(0, 20)
        cacheAhead.value = next
        prefs.cacheAhead = next
    }

    fun setCacheBack(value: Int) {
        val next = value.coerceIn(0, 20)
        cacheBack.value = next
        prefs.cacheBack = next
    }

    fun loadUsers() {
        if (!isAdmin) return
        val base = serverUrl.value
        if (base.isBlank()) return
        viewModelScope.launch {
            usersLoading.value = true
            usersError.value = null
            try {
                users.value = withContext(Dispatchers.IO) { api.listUsers(base) }
            } catch (t: Throwable) {
                usersError.value = if (isAuthError(t)) "登录已过期" else (t.message ?: "加载用户失败")
                if (isAuthError(t)) needsLogin.value = true
            } finally {
                usersLoading.value = false
            }
        }
    }

    fun createUser(user: String, password: String, role: String) {
        if (!isAdmin) return
        val base = serverUrl.value
        viewModelScope.launch {
            try {
                withContext(Dispatchers.IO) { api.createUser(base, user, password, role) }
                messages.tryEmit("用户已创建")
                usersError.value = null
                loadUsers()
            } catch (t: Throwable) {
                usersError.value = if (isAuthError(t)) "登录已过期" else (t.message ?: "创建失败")
                if (isAuthError(t)) needsLogin.value = true
            }
        }
    }

    fun resetUserPassword(user: String, password: String) {
        if (!isAdmin) return
        val base = serverUrl.value
        viewModelScope.launch {
            try {
                withContext(Dispatchers.IO) { api.resetPassword(base, user, password) }
                messages.tryEmit("密码已重置")
                usersError.value = null
            } catch (t: Throwable) {
                usersError.value = if (isAuthError(t)) "登录已过期" else (t.message ?: "重置失败")
                if (isAuthError(t)) needsLogin.value = true
            }
        }
    }

    fun deleteUser(user: String) {
        if (!isAdmin) return
        val base = serverUrl.value
        viewModelScope.launch {
            try {
                withContext(Dispatchers.IO) { api.deleteUser(base, user) }
                messages.tryEmit("用户已删除")
                usersError.value = null
                loadUsers()
            } catch (t: Throwable) {
                usersError.value = if (isAuthError(t)) "登录已过期" else (t.message ?: "删除失败")
                if (isAuthError(t)) needsLogin.value = true
            }
        }
    }

    private suspend fun loadLayout(base: String) {
        val remote = runCatching { api.fetchLayoutColumns(base) }.getOrNull()
        if (remote != null && remote > 0) {
            columns.value = remote
            prefs.columns = remote
        }
    }

    private fun clearUserData() {
        progressStore.clear()
        collectionsStore.clear()
        pauseMarkStore.clear()
        progress.value = emptyMap()
        collections.value = emptyList()
        pauseMarks.value = emptyList()
    }

    private fun isAuthError(t: Throwable): Boolean =
        t is TingshuApi.ApiException && t.code == 401

    fun scanLan() {
        if (scanning.value) return
        viewModelScope.launch {
            scanning.value = true
            foundServers.value = emptyList()
            connectError.value = null
            val found = withContext(Dispatchers.IO) {
                runCatching { container.scanner.scan() }.getOrDefault(emptyList())
            }
            foundServers.value = found
            scanning.value = false
            if (found.isEmpty()) {
                connectError.value = "没扫到听书服务（端口 8686），可以手动填地址"
            }
        }
    }

    fun rescanLibrary() {
        val base = serverUrl.value
        if (base.isBlank() || rescanning.value) return
        viewModelScope.launch {
            rescanning.value = true
            try {
                val (bookCount, trackCount) = withContext(Dispatchers.IO) { api.rescan(base) }
                messages.tryEmit("重新扫描完成：$bookCount 本书 / $trackCount 个章节")
                reload()
            } catch (t: Throwable) {
                messages.tryEmit("扫描失败：${humanError(t)}")
            } finally {
                rescanning.value = false
            }
        }
    }

    fun disconnect() {
        prefs.serverUrl = ""
        serverUrl.value = ""
        books.value = emptyList()
        libraryRoot.value = ""
        loadState.value = LoadState.Idle
        syncEnabled = false
    }

    /* ---------------- 搜索 / 排序 / 主题 / 音量 ---------------- */

    fun setSearch(value: String) {
        search.value = value
    }

    fun cycleSort() {
        val next = sort.value.next()
        sort.value = next
        prefs.sort = next.name
        messages.tryEmit("排序：${next.label}")
    }

    fun cycleTheme() {
        setTheme(theme.value.next())
    }

    fun setTheme(mode: ThemeMode) {
        theme.value = mode
        prefs.theme = mode.key
        messages.tryEmit(
            when (mode) {
                ThemeMode.AUTO -> "跟随系统"
                ThemeMode.DARK -> "夜间模式"
                ThemeMode.LIGHT -> "日间模式"
            }
        )
    }

    fun setVolume(value: Float) {
        val v = value.coerceIn(0f, 1f)
        volume.value = v
        prefs.volume = v
        player.setVolume(v)
    }

    /* ---------------- 合集 ---------------- */

    fun collectionFor(bookId: String): Collection? =
        collections.value.firstOrNull { bookId in it.bookIds }

    private fun mergeCollections(remote: List<Collection>) {
        if (remote.isEmpty()) {
            if (collections.value.isEmpty()) return
            // 服务端说没有合集：以服务端为准，避免旧缓存把已删合集又推回去
            collections.value = emptyList()
            collectionsStore.save(emptyList())
            return
        }
        val local = collections.value.associateBy { it.id }
        val merged = LinkedHashMap<String, Collection>()
        var localNewer = false
        for (r in remote) {
            val l = local[r.id]
            if (l != null && l.updatedAt > r.updatedAt) {
                merged[r.id] = l
                localNewer = true
            } else {
                merged[r.id] = r
            }
        }
        collections.value = merged.values.toList()
        collectionsStore.save(collections.value)
        if (localNewer) schedulePushCollections()
    }

    private fun saveCollections(list: List<Collection>, push: Boolean = true) {
        collections.value = list
        collectionsStore.save(list)
        if (push) schedulePushCollections()
    }

    private fun schedulePushCollections() {
        collectionsPushJob?.cancel()
        collectionsPushJob = viewModelScope.launch {
            delay(400)
            val base = serverUrl.value
            if (base.isBlank() || !syncEnabled) return@launch
            val snapshot = collections.value
            withContext(Dispatchers.IO) { runCatching { api.pushCollections(base, snapshot) } }
        }
    }

    private fun withoutBooks(
        list: List<Collection>,
        ids: Set<String>,
        exceptId: String?,
        now: Long,
    ): List<Collection> = list.map { c ->
        if (c.id == exceptId) {
            c
        } else {
            val kept = c.bookIds.filter { it !in ids }
            if (kept.size != c.bookIds.size) c.copy(bookIds = kept, updatedAt = now) else c
        }
    }

    fun createCollection(name: String, bookIds: List<String>) {
        if (bookIds.isEmpty()) {
            messages.tryEmit("至少挑一本书")
            return
        }
        val now = System.currentTimeMillis()
        val id = "c" + now.toString(36) + (100..999).random().toString(36)
        val cleaned = bookIds.distinct()
        val others = withoutBooks(collections.value, cleaned.toSet(), exceptId = null, now)
        val col = Collection(
            id = id,
            name = name.trim().ifBlank { "未命名合集" },
            bookIds = cleaned,
            createdAt = now,
            updatedAt = now,
        )
        saveCollections(others + col)
        messages.tryEmit("合集「${col.name}」已创建")
    }

    fun updateCollection(id: String, name: String, bookIds: List<String>) {
        if (bookIds.isEmpty()) {
            messages.tryEmit("至少挑一本书")
            return
        }
        val existing = collections.value.firstOrNull { it.id == id } ?: return
        val now = System.currentTimeMillis()
        val wanted = bookIds.distinct()
        val prev = existing.bookIds.filter { it in wanted }
        val added = wanted.filter { it !in prev }
        val ordered = prev + added
        val others = withoutBooks(collections.value, ordered.toSet(), exceptId = id, now)
        saveCollections(
            others.map {
                if (it.id == id) {
                    it.copy(name = name.trim().ifBlank { "未命名合集" }, bookIds = ordered, updatedAt = now)
                } else {
                    it
                }
            }
        )
        messages.tryEmit("合集已更新")
    }

    fun deleteCollection(id: String) {
        val col = collections.value.firstOrNull { it.id == id } ?: return
        saveCollections(collections.value.filterNot { it.id == id })
        messages.tryEmit("合集「${col.name}」已删除")
    }

    fun toggleBookInCollection(book: Book, collectionId: String) {
        val col = collections.value.firstOrNull { it.id == collectionId } ?: return
        val now = System.currentTimeMillis()
        if (book.id in col.bookIds) {
            saveCollections(
                collections.value.map {
                    if (it.id == collectionId) it.copy(bookIds = it.bookIds - book.id, updatedAt = now) else it
                }
            )
            messages.tryEmit("已移出「${col.name}」")
            return
        }
        val others = withoutBooks(collections.value, setOf(book.id), exceptId = collectionId, now)
        saveCollections(
            others.map {
                if (it.id == collectionId) it.copy(bookIds = it.bookIds + book.id, updatedAt = now) else it
            }
        )
        messages.tryEmit("已加入「${col.name}」")
    }

    fun removeBookFromCollection(bookId: String, collectionId: String) {
        val now = System.currentTimeMillis()
        saveCollections(
            collections.value.map {
                if (it.id == collectionId) it.copy(bookIds = it.bookIds - bookId, updatedAt = now) else it
            }
        )
    }

    fun moveCollectionBook(collectionId: String, from: Int, to: Int) {
        val col = collections.value.firstOrNull { it.id == collectionId } ?: return
        if (from !in col.bookIds.indices || to !in col.bookIds.indices || from == to) return
        val ids = col.bookIds.toMutableList()
        val item = ids.removeAt(from)
        ids.add(to, item)
        val now = System.currentTimeMillis()
        saveCollections(
            collections.value.map {
                if (it.id == collectionId) it.copy(bookIds = ids, updatedAt = now) else it
            }
        )
    }

    /* ---------------- 暂停记录 ---------------- */

    fun recordPauseMark(reason: String) {
        addPauseMark(reason, playerState.value)
    }

    private fun addPauseMark(reason: String, state: PlayerUiState) {
        val bookId = state.bookId ?: return
        val time = state.positionMs / 1000.0
        if (time < 1 && reason != "timer-start") return

        val book = books.value.firstOrNull { it.id == bookId }
        val index = state.index.coerceAtLeast(0)
        val trackTitle = book?.tracks?.getOrNull(index)?.title ?: state.trackTitle
        addPauseMarkFor(
            bookId = bookId,
            index = index,
            timeSeconds = time,
            reason = reason,
            bookTitle = book?.title ?: state.bookTitle,
            trackTitle = trackTitle,
        )
    }

    /** 指定书 / 章节 / 位置地记一笔，定时在章节结束时触发的记录会用到。 */
    private fun addPauseMarkFor(
        bookId: String,
        index: Int,
        timeSeconds: Double,
        reason: String,
        bookTitle: String? = null,
        trackTitle: String? = null,
    ) {
        val now = System.currentTimeMillis()
        val book = books.value.firstOrNull { it.id == bookId }
        val safeIndex = index.coerceAtLeast(0)
        val mark = PauseMark(
            id = "pm-$now-${(1000..9999).random()}",
            bookId = bookId,
            bookTitle = bookTitle ?: book?.title ?: playerState.value.bookTitle,
            index = safeIndex,
            trackTitle = trackTitle
                ?: book?.tracks?.getOrNull(safeIndex)?.title
                ?: playerState.value.trackTitle,
            time = timeSeconds,
            reason = reason,
            createdAt = now,
            source = PauseMark.SOURCE_APP,
        )
        pauseMarks.value = (pauseMarks.value + mark).sortedByDescending { it.createdAt }
        pauseMarkStore.save(pauseMarks.value)
        pauseMarkGuardUntil = now + 2000
        schedulePushPauseMarks()
    }

    fun deletePauseMark(id: String) {
        pauseMarks.value = pauseMarks.value.filterNot { it.id == id }
        markRemoved(listOf(id))
        pauseMarkStore.save(pauseMarks.value)
        schedulePushPauseMarks()
        messages.tryEmit("已删除这条记录")
    }

    fun clearPauseMarks(bookId: String? = null) {
        val doomed = pauseMarks.value.filter { bookId == null || it.bookId == bookId }.map { it.id }
        pauseMarks.value = if (bookId == null) {
            emptyList()
        } else {
            pauseMarks.value.filterNot { it.bookId == bookId }
        }
        markRemoved(doomed)
        pauseMarkStore.save(pauseMarks.value)
        schedulePushPauseMarks()
        messages.tryEmit("已清空暂停记录")
    }

    private fun markRemoved(ids: List<String>) {
        if (ids.isEmpty()) return
        val now = System.currentTimeMillis()
        ids.forEach { id -> if (id.isNotBlank()) pmRemoved[id] = now }
        pruneRemoved()
        pauseMarkStore.saveRemoved(pmRemoved)
    }

    /** 90 天前的墓碑没必要一直留着，推送前顺手清掉（网页端同样处理）。 */
    private fun pruneRemoved() {
        val cutoff = System.currentTimeMillis() - 90L * 24 * 3600 * 1000
        pmRemoved.entries.removeIf { it.value in 1 until cutoff }
    }

    fun pauseMarksFor(bookId: String?): List<PauseMark> =
        pauseMarks.value.filter { bookId == null || it.bookId == bookId }

    fun playFromMark(mark: PauseMark) {
        val book = books.value.firstOrNull { it.id == mark.bookId }
        if (book == null) {
            messages.tryEmit("这本书已不在书架")
            return
        }
        playBook(book, startIndex = mark.index, positionMs = (mark.time * 1000).toLong())
    }

    private fun schedulePushPauseMarks() {
        pausePushJob?.cancel()
        pausePushJob = viewModelScope.launch {
            delay(500)
            val base = serverUrl.value
            if (base.isBlank()) return@launch
            // 先拉一遍合并，再整体写回；只推本地列表会把另一端刚记的覆盖掉
            runCatching { pullPauseMarks(base) }
            pruneRemoved()
            val snapshot = pauseMarks.value
            withContext(Dispatchers.IO) {
                runCatching { api.pushPauseMarks(base, snapshot, pmRemoved) }
            }
        }
    }

    /** 把服务器上的记录与墓碑并进本地；返回 true 表示本地有服务器还没有的记录，需要补推一次。 */
    private suspend fun pullPauseMarks(base: String): Boolean {
        val remote = withContext(Dispatchers.IO) {
            runCatching { api.fetchPauseMarks(base) }.getOrNull()
        } ?: return false

        var changed = false
        // 墓碑合并：两边都记着，取更晚的删除时间
        remote.removed.forEach { (id, ts) ->
            if (ts > (pmRemoved[id] ?: 0L)) {
                pmRemoved[id] = ts
                changed = true
            }
        }
        if (changed) pauseMarkStore.saveRemoved(pmRemoved)

        val map = pauseMarks.value.associateBy { it.id }.toMutableMap()
        // 墓碑生效：服务器说删过的，本地这份也删掉（id 唯一，删掉就不会再合法出现）
        val stale = map.keys.filter { pmRemoved.containsKey(it) }
        if (stale.isNotEmpty()) {
            stale.forEach { map.remove(it) }
            changed = true
        }
        for (r in remote.items) {
            // 删过的不再从服务器并回来，否则删了等于没删
            if (pmRemoved.containsKey(r.id)) continue
            val l = map[r.id]
            if (l == null || l.createdAt <= r.createdAt) {
                if (l != r) changed = true
                map[r.id] = r
            }
        }
        if (changed) {
            pauseMarks.value = map.values.sortedByDescending { it.createdAt }
            pauseMarkStore.save(pauseMarks.value)
        }
        val remoteIds = remote.items.mapTo(HashSet()) { it.id }
        return map.keys.any { id -> id !in remoteIds && !pmRemoved.containsKey(id) }
    }

    /* ---------------- 进度同步 ---------------- */

    private suspend fun pullProgress(base: String) {
        lastPullAt = System.currentTimeMillis()
        val remote = withContext(Dispatchers.IO) {
            runCatching { api.fetchProgress(base) }.getOrNull()
        } ?: return
        mergeRemoteProgress(remote)
    }

    /** 把服务器进度并进本地：时间戳新的那一份胜出，避免旧响应盖掉播放中的新位置。 */
    private fun mergeRemoteProgress(remote: Map<String, RemoteProgress>) {
        if (remote.isEmpty()) return
        val merged = progress.value.toMutableMap()
        var changed = false
        for ((hex, rec) in remote) {
            val bookId = Hex.decode(hex) ?: continue
            val local = merged[bookId]
            val localReal = local?.isReal == true
            val remoteReal = rec.time > 1.0 || rec.done.isNotEmpty()
            if (localReal && (local?.updatedAt ?: 0L) >= rec.updatedAt) continue
            if (!localReal && !remoteReal) continue
            merged[bookId] = Progress(rec.index, rec.time, rec.done, rec.updatedAt)
            changed = true
        }
        if (changed) {
            progress.value = merged
            progressStore.save(merged)
        }
    }

    private fun onPlayerUpdate(state: PlayerUiState) {
        val now = System.currentTimeMillis()
        val paused = wasPlaying && !state.isPlaying
        if (paused && now >= pauseMarkGuardUntil) {
            addPauseMark("pause", state)
        }
        wasPlaying = state.isPlaying

        val bookId = state.bookId ?: return
        if (now - lastProgressAt < 900 && !paused) return
        lastProgressAt = now

        val current = progress.value[bookId] ?: Progress()
        val seconds = state.positionMs / 1000.0
        val time = if (state.index != current.index && state.positionMs < 1500) 0.0 else seconds
        val updated = current.copy(
            index = state.index,
            time = time,
            updatedAt = now,
        )
        progress.value = progress.value + (bookId to updated)
        persistSoon()
        pushProgress(bookId, updated, force = paused)
    }

    private fun onTransition(transition: Transition) {
        // 手动下一章、自动播完、从目录跳章都要继续往后预缓存。
        books.value.firstOrNull { it.id == transition.bookId }?.let { book ->
            if (transition.toIndex in book.tracks.indices) prefetchNext(book, transition.toIndex)
        }
        val finished = transition.reason == Player.MEDIA_ITEM_TRANSITION_REASON_AUTO ||
            transition.reason == Transition.REASON_ENDED
        if (!finished) return

        val current = progress.value[transition.bookId] ?: Progress()
        val done = (current.done + transition.fromIndex).distinct().sorted()
        val updated = current.copy(
            index = transition.toIndex,
            time = 0.0,
            done = done,
            updatedAt = System.currentTimeMillis(),
        )
        progress.value = progress.value + (transition.bookId to updated)
        progressStore.save(progress.value)
        pushProgress(transition.bookId, updated, force = true)

        if (sleep.value.atChapterEnd) {
            // 「播完本章」型的定时：记在刚播完的那一章上，位置用它的末尾；
            // 直接拿 playerState 会是下一章 0:00，记录会被 time<1 的规则吞掉
            addPauseMarkFor(
                bookId = transition.bookId,
                index = transition.fromIndex,
                timeSeconds = current.time.coerceAtLeast(1.0),
                reason = "timer",
            )
            player.pause()
            sleep.value = SleepState()
            messages.tryEmit("本章已播完，定时暂停")
        }
    }

    private fun persistSoon() {
        if (persistJob?.isActive == true) return
        persistJob = viewModelScope.launch {
            delay(1500)
            progressStore.save(progress.value)
        }
    }

    fun flush() {
        persistJob?.cancel()
        progressStore.save(progress.value)
        pauseMarkStore.save(pauseMarks.value)
        val state = playerState.value
        val bookId = state.bookId ?: return
        val record = progress.value[bookId] ?: return
        pushProgress(bookId, record, force = true)
    }

    private fun pushProgress(bookId: String, record: Progress, force: Boolean) {
        if (!syncEnabled) return
        val base = serverUrl.value
        if (base.isBlank()) return

        val key = "${record.index}|${record.time}|${record.done.joinToString(",")}"
        if (lastPushKey[bookId] == key) return
        val now = System.currentTimeMillis()
        if (!force && now - (lastPushAt[bookId] ?: 0L) < 15000) return
        lastPushAt[bookId] = now
        lastPushKey[bookId] = key

        viewModelScope.launch {
            withContext(Dispatchers.IO) {
                runCatching { api.pushProgress(base, bookId, record) }
            }
        }
    }

    /* ---------------- 已读状态：全本 / 多章批量 ---------------- */

    /**
     * 批量改章节的「已读完」标记。
     * 全本未读时顺手把播放位置清零，否则进度条还停在半路；
     * 正在放这本书的话不动位置，免得和播放器打架。
     */
    fun setChaptersDone(book: Book, indices: Iterable<Int>, done: Boolean) {
        val valid = indices.filter { it in book.tracks.indices }.toSet()
        if (valid.isEmpty()) return

        val current = progress.value[book.id] ?: Progress()
        val nextDone = ChapterMarks.apply(current.done, valid, done, book.tracks.size)
        val clearingAll = !done && valid.size >= book.tracks.size
        val activelyPlaying = playerState.value.bookId == book.id && playerState.value.isPlaying
        val resetPos = clearingAll && !activelyPlaying

        val updated = current.copy(
            index = if (resetPos) 0 else current.index,
            time = if (resetPos) 0.0 else current.time,
            done = nextDone,
            updatedAt = System.currentTimeMillis(),
        )
        progress.value = progress.value + (book.id to updated)
        progressStore.save(progress.value)
        pushProgress(book.id, updated, force = true)

        messages.tryEmit(
            when {
                clearingAll -> "已把全书标为未读"
                valid.size >= book.tracks.size && done -> "已把全书 ${book.chapterCount} 章标为已读"
                done -> "已把 ${valid.size} 章标为已读"
                else -> "已把 ${valid.size} 章标为未读"
            }
        )
    }

    fun markAllChaptersRead(book: Book) = setChaptersDone(book, book.tracks.indices.toList(), true)

    fun markAllChaptersUnread(book: Book) = setChaptersDone(book, book.tracks.indices.toList(), false)

    /* ---------------- 编辑 / 删除书籍 ---------------- */

    fun saveBookMeta(
        book: Book,
        title: String,
        description: String,
        palette: Int?,
        coverBytes: ByteArray? = null,
        coverType: String? = null,
        removeCover: Boolean = false,
    ) {
        viewModelScope.launch {
            val hex = Hex.encode(book.id)
            val newCover = withContext(Dispatchers.IO) {
                when {
                    coverBytes != null -> covers.saveRaw(hex, coverBytes)
                    removeCover -> {
                        covers.delete(hex)
                        null
                    }
                    else -> book.coverFile
                }
            }
            val pushBytes = withContext(Dispatchers.IO) {
                when {
                    coverBytes != null -> coverBytes
                    removeCover -> null
                    else -> newCover?.let { file ->
                        runCatching {
                            if (file.length() in 1..MAX_COVER_PUSH_BYTES) file.readBytes() else null
                        }.getOrNull()
                    }
                }
            }

            // 封面意图：新封面 / 明确删除 / 没动（没动时 v2 不用再传一遍封面）。
            // 「没动」但本地封面从没确认同步过（比如上次保存时断网），仍然要传一次。
            val coverSynced = withContext(Dispatchers.IO) { covers.sourceOf(hex) != null }
            val coverIntent = when {
                coverBytes != null -> CoverIntent.SET
                removeCover -> CoverIntent.CLEAR
                pushBytes != null && !coverSynced -> CoverIntent.SET
                else -> CoverIntent.KEEP
            }

            val finalTitle = title.trim().ifBlank { book.folderTitle }
            val storeTitle = if (finalTitle == book.folderTitle) "" else finalTitle
            val newDesc = description.trim()
            val base = serverUrl.value
            val ok = if (base.isNotBlank()) {
                withContext(Dispatchers.IO) {
                    runCatching {
                        api.pushMeta(
                            base = base,
                            bookId = book.id,
                            title = storeTitle,
                            description = newDesc,
                            palette = palette,
                            coverBytes = pushBytes,
                            coverType = if (pushBytes != null) coverType ?: "image/jpeg" else null,
                            coverIntent = coverIntent,
                        )
                    }.getOrDefault(false)
                }
            } else {
                false
            }

            // 传成功后记下「这张封面已经在服务器上」，之后只改文字就不用再传
            if (ok && coverIntent == CoverIntent.SET) {
                withContext(Dispatchers.IO) { covers.markSource(hex, "pushed") }
            }

            books.value = books.value.map { b ->
                if (b.id == book.id) {
                    b.copy(
                        title = finalTitle,
                        description = newDesc,
                        palette = palette,
                        coverFile = newCover,
                    )
                } else {
                    b
                }
            }
            // 书名/封面进了快照，本地改过就得让快照失效，否则下次冷启动还是旧值
            withContext(Dispatchers.IO) { repository.invalidateShelf(base) }
            messages.tryEmit(if (ok) "已保存并同步" else "已保存到本机，但没同步到路由器")
        }
    }

    fun deleteBook(book: Book) {
        val base = serverUrl.value
        if (base.isBlank()) return
        viewModelScope.launch {
            val ok = withContext(Dispatchers.IO) {
                runCatching { api.deleteBook(base, book.folderId) }.getOrDefault(false)
            }
            if (!ok) {
                messages.tryEmit("删除失败，检查路由器和书架目录")
                return@launch
            }
            if (playerState.value.bookId == book.id) player.stop()

            val hex = Hex.encode(book.id)
            withContext(Dispatchers.IO) { covers.delete(hex) }

            progress.value = progress.value - book.id
            progressStore.save(progress.value)

            val now = System.currentTimeMillis()
            if (collections.value.any { book.id in it.bookIds }) {
                saveCollections(
                    collections.value.map {
                        if (book.id in it.bookIds) {
                            it.copy(bookIds = it.bookIds - book.id, updatedAt = now)
                        } else {
                            it
                        }
                    }
                )
            }

            val marks = pauseMarks.value.filterNot { it.bookId == book.id }
            if (marks.size != pauseMarks.value.size) {
                pauseMarks.value = marks
                pauseMarkStore.save(marks)
                schedulePushPauseMarks()
            }

            withContext(Dispatchers.IO) { runCatching { api.rescan(base) } }
            reload()
            messages.tryEmit("已删除「${book.title}」")
        }
    }

    /** 读取图片（按需降采样），交给裁切弹窗让用户自己选区域。 */
    suspend fun loadCoverBitmap(uri: Uri): Bitmap? = withContext(Dispatchers.IO) {
        runCatching {
            val resolver = getApplication<Application>().contentResolver
            val bounds = BitmapFactory.Options().apply { inJustDecodeBounds = true }
            resolver.openInputStream(uri).use { BitmapFactory.decodeStream(it, null, bounds) }
            if (bounds.outWidth <= 0 || bounds.outHeight <= 0) return@runCatching null

            var sample = 1
            while (max(bounds.outWidth, bounds.outHeight) / sample > 2048) sample *= 2
            val opts = BitmapFactory.Options().apply { inSampleSize = sample }
            resolver.openInputStream(uri).use { BitmapFactory.decodeStream(it, null, opts) }
        }.getOrNull()
    }

    /* ---------------- 上传 ---------------- */

    fun uploadFolder(treeUri: Uri) {
        val base = serverUrl.value
        if (base.isBlank()) {
            uploadState.value = UploadState.Error("还没连接服务器")
            return
        }
        if (uploadState.value is UploadState.Running) return

        viewModelScope.launch {
            uploadState.value = UploadState.Running(label = "正在读取文件夹…")
            try {
                val files = withContext(Dispatchers.IO) { collectFolderFiles(treeUri) }
                if (files.isEmpty()) {
                    uploadState.value = UploadState.Error("没有可上传的音频文件")
                    return@launch
                }
                var bytes = 0L
                var ok = 0
                var failed = 0
                files.forEachIndexed { index, pair ->
                    val (rel, uri) = pair
                    val size = withContext(Dispatchers.IO) {
                        val temp = runCatching { copyUriToTemp(uri) }.getOrNull()
                        if (temp == null) {
                            null
                        } else {
                            try {
                                api.uploadFile(base, rel, temp)
                            } finally {
                                temp.delete()
                            }
                        }
                    }
                    if (size != null) {
                        ok++
                        bytes += size
                    } else {
                        failed++
                    }
                    uploadState.value = UploadState.Running(
                        done = index + 1,
                        total = files.size,
                        bytes = bytes,
                        label = rel.substringAfterLast('/'),
                    )
                }
                uploadState.value = UploadState.Running(files.size, files.size, bytes, "正在整理书库…")
                withContext(Dispatchers.IO) { runCatching { api.rescan(base) } }
                reload()
                uploadState.value = UploadState.Done(ok, failed)
            } catch (t: Throwable) {
                uploadState.value = UploadState.Error(t.message ?: "上传失败")
            }
        }
    }

    fun uploadArchive(uri: Uri, displayName: String) {
        val base = serverUrl.value
        if (base.isBlank()) {
            uploadState.value = UploadState.Error("还没连接服务器")
            return
        }
        if (uploadState.value is UploadState.Running) return

        viewModelScope.launch {
            uploadState.value = UploadState.Running(label = "正在解析压缩包…")
            try {
                val (ok, failed) = withContext(Dispatchers.IO) {
                    importer.import(
                        uri = uri,
                        displayName = displayName,
                        onEntry = { rel, file -> api.uploadFile(base, rel, file) != null },
                        onProgress = { done, total, name ->
                            uploadState.value = UploadState.Running(done, total, 0L, name)
                        },
                    )
                }
                uploadState.value = UploadState.Running(ok + failed, ok + failed, 0L, "正在整理书库…")
                withContext(Dispatchers.IO) { runCatching { api.rescan(base) } }
                reload()
                uploadState.value = UploadState.Done(ok, failed)
            } catch (t: Throwable) {
                uploadState.value = UploadState.Error(t.message ?: "导入失败")
            }
        }
    }

    fun resetUploadState() {
        uploadState.value = UploadState.Idle
    }

    private fun collectFolderFiles(treeUri: Uri): List<Pair<String, Uri>> {
        val resolver = getApplication<Application>().contentResolver
        val root = DocumentFile.fromTreeUri(getApplication(), treeUri) ?: return emptyList()
        val rootName = root.name?.takeIf { it.isNotBlank() } ?: "上传"
        val raw = ArrayList<Pair<String, Uri>>()

        fun walk(dir: DocumentFile, prefix: String) {
            dir.listFiles().forEach { child ->
                val name = child.name ?: return@forEach
                if (name.startsWith(".")) return@forEach
                if (child.isDirectory) {
                    walk(child, "$prefix$name/")
                } else if (isUploadable(name)) {
                    raw.add(("$prefix$name") to child.uri)
                }
            }
        }
        walk(root, "$rootName/")
        if (raw.isEmpty()) return emptyList()

        val stripped = stripWrapperRoot(raw.map { it.first })
        return raw.mapIndexedNotNull { i, pair ->
            val rel = stripped.getOrElse(i) { pair.first }
            if (rel.contains('/')) rel to pair.second else null
        }
    }

    private fun copyUriToTemp(uri: Uri): File {
        val app = getApplication<Application>()
        val temp = File(app.cacheDir, "upload-${System.nanoTime()}.bin")
        val input = app.contentResolver.openInputStream(uri) ?: throw IOException("无法读取文件")
        input.use { source ->
            temp.outputStream().use { output -> source.copyTo(output, 64 * 1024) }
        }
        return temp
    }

    /* ---------------- 服务器备份（仅管理员） ---------------- */

    fun loadBackupInfo(mode: String, user: String) {
        val base = serverUrl.value
        if (base.isBlank() || !isAdmin) {
            backupInfo.value = null
            return
        }
        viewModelScope.launch {
            try {
                backupInfo.value = withContext(Dispatchers.IO) { api.backupInfo(base, mode, user) }
            } catch (t: Throwable) {
                backupInfo.value = null
                messages.tryEmit("读取备份信息失败：${t.message ?: "请检查网络"}")
            }
        }
    }

    /** 用系统 DownloadManager 下载：媒体库几十 GB 也不会把 App 压垮。 */
    fun downloadBackup(mode: String, user: String): Boolean {
        if (!isAdmin) {
            messages.tryEmit("只有管理员可以备份")
            return false
        }
        val base = serverUrl.value
        if (base.isBlank()) {
            messages.tryEmit("还没连接服务器")
            return false
        }
        val d = api.backupDownload(base, mode, user)
        val app = getApplication<Application>()
        val dm = app.getSystemService(Context.DOWNLOAD_SERVICE) as? DownloadManager ?: return false
        val req = DownloadManager.Request(Uri.parse(d.url)).apply {
            d.headers.forEach { (k, v) -> addRequestHeader(k, v) }
            setTitle("听书备份：$mode")
            setDescription(d.fileName)
            setMimeType("application/gzip")
            setNotificationVisibility(DownloadManager.Request.VISIBILITY_VISIBLE_NOTIFY_COMPLETED)
            setDestinationInExternalPublicDir(Environment.DIRECTORY_DOWNLOADS, d.fileName)
        }
        dm.enqueue(req)
        messages.tryEmit("已开始下载备份，完成后到「下载」目录查看")
        return true
    }

    fun restoreBackup(mode: String, user: String, uri: Uri, size: Long) {
        if (!isAdmin) {
            messages.tryEmit("只有管理员可以恢复备份")
            return
        }
        val base = serverUrl.value
        if (base.isBlank()) {
            messages.tryEmit("还没连接服务器")
            return
        }
        viewModelScope.launch {
            backupBusy.value = true
            try {
                val resolver = getApplication<Application>().contentResolver
                val n = api.restoreBackup(base, mode, user, size) { resolver.openInputStream(uri) }
                messages.tryEmit("恢复完成，共 $n 个条目")
            } catch (t: Throwable) {
                messages.tryEmit("恢复失败：${t.message ?: "请检查备份包"}")
            } finally {
                backupBusy.value = false
            }
        }
    }

    /* ---------------- 进度备份 ---------------- */

    fun exportProgress(uri: Uri) {
        viewModelScope.launch {
            val json = ProgressBackup.exportJson(progress.value)
            val ok = withContext(Dispatchers.IO) {
                runCatching {
                    val stream = getApplication<Application>().contentResolver.openOutputStream(uri)
                        ?: return@runCatching false
                    stream.bufferedWriter().use { it.write(json) }
                    true
                }.getOrDefault(false)
            }
            messages.tryEmit(if (ok) "进度已导出" else "导出失败")
        }
    }

    fun importProgress(uri: Uri) {
        viewModelScope.launch {
            val text = withContext(Dispatchers.IO) {
                runCatching {
                    getApplication<Application>().contentResolver.openInputStream(uri)
                        ?.bufferedReader()?.use { it.readText() }
                }.getOrNull()
            }
            if (text == null) {
                messages.tryEmit("读取文件失败")
                return@launch
            }
            val items = ProgressBackup.parse(text)
            if (items == null) {
                messages.tryEmit("不是听书进度备份文件")
                return@launch
            }

            val merged = progress.value.toMutableMap()
            var added = 0
            var updated = 0
            val changed = ArrayList<Pair<String, Progress>>()
            for ((id, rec) in items) {
                val local = merged[id]
                if (local != null && local.updatedAt >= rec.updatedAt) continue
                merged[id] = rec
                if (local == null) added++ else updated++
                changed.add(id to rec)
            }
            if (changed.isEmpty()) {
                messages.tryEmit("没有更新的记录")
                return@launch
            }

            progress.value = merged
            progressStore.save(merged)
            val base = serverUrl.value
            if (base.isNotBlank() && syncEnabled) {
                withContext(Dispatchers.IO) {
                    changed.forEach { (id, p) -> runCatching { api.pushProgress(base, id, p) } }
                }
            }
            messages.tryEmit("导入完成：新增 $added 本，更新 $updated 本")
        }
    }

    /* ---------------- 播放 ---------------- */

    fun playBook(
        book: Book,
        startIndex: Int? = null,
        fromBeginning: Boolean = false,
        positionMs: Long? = null,
    ) {
        // 用最新的 books 状态，避免刚编辑完封面就点播放时拿到旧封面
        val target = books.value.firstOrNull { it.id == book.id } ?: book
        if (target.tracks.isEmpty()) return
        val record = progress.value[target.id]
        val index = (startIndex ?: record?.index ?: 0).coerceIn(0, target.tracks.lastIndex)
        val start = when {
            positionMs != null -> positionMs.coerceAtLeast(0L)
            startIndex != null || fromBeginning -> 0L
            else -> ((record?.time ?: 0.0) * 1000).toLong().coerceAtLeast(0L)
        }

        // 滑动窗口：只构造当前章节附近的 MediaItem，点播放不用先建几千个对象再跨进程传。
        player.setPlaylist(target.id, target.tracks.size, index, start) { i ->
            buildMediaItem(target, i)
        }
        player.setSpeed(prefs.speed)
        player.setVolume(volume.value)
        prefs.lastBookId = target.id
        prefetchNext(target, index)
    }

    /**
     * 播放第 N 章时，单线程按顺序把后面 5 章音频下载到媒体缓存。
     * 下载完一章才继续下一章，避免弱网下抢占正在播放的带宽；
     * 中途切章会取消旧队列，.part 临时文件下次会被覆盖。
     */
    private fun prefetchNext(book: Book, fromIndex: Int) {
        if (prefetchPaused) return
        val base = serverUrl.value.ifBlank { prefs.serverUrl }
        if (base.isBlank() || book.tracks.isEmpty()) return
        prefetchJob?.cancel()
        prefetchJob = viewModelScope.launch(Dispatchers.IO) {
            val ahead = cacheAhead.value
            val back = cacheBack.value
            val start = (fromIndex + 1).coerceAtMost(book.tracks.lastIndex)
            val end = (fromIndex + ahead).coerceAtMost(book.tracks.lastIndex)
            val keepFirst = (fromIndex - back).coerceAtLeast(0)
            val keep = keepFirst..end.coerceAtLeast(keepFirst)
            val protectedFiles = keep.filter { it in book.tracks.indices }
                .map { i -> audioCache.fileOf(base, book.tracks[i].path) }

            // 向前只登记已经存在的缓存，绝不主动下载；没有就跳过。
            for (i in keepFirst until fromIndex) {
                if (i !in book.tracks.indices) continue
                val track = book.tracks[i]
                if (audioCache.has(base, track.path)) audioCache.mark(base, track.path, book.id, i)
            }
            if (fromIndex in book.tracks.indices) {
                val current = book.tracks[fromIndex]
                if (audioCache.has(base, current.path)) {
                    audioCache.mark(base, current.path, book.id, fromIndex)
                }
            }

            // 向后才是主动预缓存，按用户设置的集数顺序下载。
            for (i in start..end) {
                if (!isActive) break
                val track = book.tracks[i]
                val cached = audioCache.cachedFile(base, track.path)
                if (cached != null) {
                    audioCache.mark(base, track.path, book.id, i)
                } else {
                    val target = audioCache.fileOf(base, track.path)
                    if (api.downloadAudio(track.url, target)) audioCache.mark(base, track.path, book.id, i)
                }
                mediaCacheSize.value = audioCache.sizeBytes()
                mediaCacheCount.value = audioCache.count()
            }

            // 只保留当前书 [fromIndex-back, fromIndex+ahead] 的缓存，其它书不动。
            audioCache.retain(book.id, keep, protectedFiles, AudioCacheStore.MAX_BYTES)
            mediaCacheSize.value = audioCache.sizeBytes()
            mediaCacheCount.value = audioCache.count()
        }
    }

    fun resumeBook(): Book? {
        val last = books.value.firstOrNull { it.id == prefs.lastBookId }
        if (last != null) return last
        val recent = progress.value.entries
            .filter { it.value.isReal }
            .maxByOrNull { it.value.updatedAt }
            ?: return null
        return books.value.firstOrNull { it.id == recent.key }
    }

    fun playAt(index: Int) {
        player.playAt(index)
    }

    fun togglePlayback() {
        if (playerState.value.bookId == null) {
            val book = resumeBook() ?: books.value.firstOrNull() ?: return
            playBook(book)
            return
        }
        player.toggle()
    }

    fun seekTo(positionMs: Long) = player.seekTo(positionMs)
    fun seekBy(deltaMs: Long) = player.seekBy(deltaMs)
    fun nextChapter() = player.next()
    fun previousChapter() = player.previous()

    fun setSpeed(speed: Float) {
        prefs.speed = speed
        player.setSpeed(speed)
    }

    /* ---------------- 定时关闭 ---------------- */

    fun setSleepMinutes(minutes: Int, finishCurrentChapter: Boolean = false) {
        if (playerState.value.bookId != null) {
            recordPauseMark("timer-start")
        }
        sleep.value = SleepState(
            active = true,
            endsAt = System.currentTimeMillis() + minutes * 60_000L,
            minutes = minutes,
            finishCurrentChapter = finishCurrentChapter,
        )
        armSleep()
        messages.tryEmit(
            if (finishCurrentChapter) "$minutes 分钟后播完本集暂停"
            else "$minutes 分钟后暂停"
        )
    }

    fun setSleepAtChapterEnd() {
        if (playerState.value.bookId != null) {
            recordPauseMark("timer-start")
        }
        sleep.value = SleepState(active = true, atChapterEnd = true)
        sleepJob?.cancel()
        messages.tryEmit("本章播完后暂停")
    }

    fun cancelSleep() {
        sleepJob?.cancel()
        sleep.value = SleepState()
        messages.tryEmit("已取消定时")
    }

    private fun armSleep() {
        sleepJob?.cancel()
        val current = sleep.value
        if (!current.active || current.atChapterEnd) return
        sleepJob = viewModelScope.launch {
            while (isActive) {
                val left = current.endsAt - System.currentTimeMillis()
                if (left <= 0) {
                    if (current.finishCurrentChapter && playerState.value.isPlaying) {
                        // 到点后不立刻停，等当前这一集播完；onTransition 会处理暂停
                        sleep.value = SleepState(
                            active = true,
                            atChapterEnd = true,
                            finishCurrentChapter = true,
                        )
                        messages.tryEmit("定时到点，本集播完后暂停")
                    } else {
                        addPauseMark("timer", playerState.value)
                        player.pause()
                        sleep.value = SleepState()
                        messages.tryEmit("定时结束，已暂停")
                    }
                    break
                }
                delay(1000)
            }
        }
    }

    /* ---------------- 内部 ---------------- */

    private fun buildMediaItem(book: Book, index: Int): MediaItem {
        val extras = Bundle().apply {
            putString(PlaybackController.KEY_BOOK_ID, book.id)
            putString(PlaybackController.KEY_BOOK_TITLE, book.title)
            putString(PlaybackController.KEY_COVER_FILE, book.coverFile?.absolutePath.orEmpty())
            putString(PlaybackController.KEY_COVER_URL, book.coverUrl.orEmpty())
        }

        // 通知栏/锁屏封面要和书架一致：优先用 meta 里解出来的本地封面，其次才用文件夹封面
        val artworkUri = book.coverFile?.let { Uri.fromFile(it) }
            ?: book.coverUrl?.takeIf { it.isNotBlank() }?.let { Uri.parse(it) }

        val track = book.tracks[index]
        val metadata = MediaMetadata.Builder()
            .setTitle(track.title)
            .setArtist(book.title)
            .setAlbumTitle(book.title)
            .setTrackNumber(index + 1)
            .setExtras(extras)
            .apply { artworkUri?.let { setArtworkUri(it) } }
            .build()

        // 命中媒体缓存就直接播本地文件；没有缓存时无缝回退远程 URL。
        val base = serverUrl.value.ifBlank { prefs.serverUrl }
        val cached = if (base.isBlank()) null else audioCache.cachedFile(base, track.path)
        val uri = cached?.let { Uri.fromFile(it) } ?: Uri.parse(track.url)

        return MediaItem.Builder()
            .setMediaId("${book.id}#$index")
            .setUri(uri)
            .setMediaMetadata(metadata)
            .build()
    }

    private fun humanError(t: Throwable): String {
        val raw = t.message?.trim().orEmpty()
        if (raw.isEmpty()) return "加载失败，请重试"
        return when {
            raw.contains("Failed to connect", true) ||
                raw.contains("Connection refused", true) ||
                raw.contains("ECONNREFUSED", true) -> "连不上服务器，检查地址和路由器状态"
            raw.contains("timeout", true) || raw.contains("timed out", true) ->
                "连接超时，确认手机和路由器在同一个 Wi-Fi"
            raw.startsWith("HTTP") -> "服务器返回错误：$raw"
            else -> raw.take(90)
        }
    }

    private companion object {
        const val MAX_COVER_PUSH_BYTES = 1_000_000L
    }
}
