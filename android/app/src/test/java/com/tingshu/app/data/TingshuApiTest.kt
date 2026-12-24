package com.tingshu.app.data

import kotlinx.coroutines.runBlocking
import org.junit.After
import org.junit.Assert.assertEquals
import org.junit.Assert.assertNotNull
import org.junit.Assert.assertNull
import org.junit.Assert.assertTrue
import org.junit.Before
import org.junit.Test
import java.io.InputStream
import java.net.InetAddress
import java.net.ServerSocket
import java.util.concurrent.ConcurrentHashMap

/**
 * 用本地 HTTP 服务模拟 uhttpd 的返回，验证客户端解析和请求体与服务端 CGI 完全对得上。
 *
 * 这里手写一个极简 HTTP/1.1 服务，避免测试依赖 JDK 的 jdk.httpserver 模块。
 */
class TingshuApiTest {

    private lateinit var server: TinyHttpServer
    private lateinit var base: String
    private val captured = ConcurrentHashMap<String, String>()
    private val api = TingshuApi()

    @Before
    fun setUp() {
        server = TinyHttpServer { method, path, body ->
            captured["$method $path"] = body
            when {
                path.endsWith("/library.json") -> LIBRARY
                path.endsWith("/cgi-ts/meta") ->
                    if (method == "POST") """{"ok":true}""" else META
                path.endsWith("/cgi-ts/progress") ->
                    if (method == "POST") """{"ok":true}""" else PROGRESS
                path.endsWith("/cgi-ts/collections") ->
                    if (method == "POST") """{"ok":true}""" else COLLECTIONS
                path.endsWith("/cgi-ts/pausemarks") ->
                    if (method == "POST") """{"ok":true}""" else PAUSEMARKS
                path.contains("/cgi-ts/manage") -> """{"ok":true,"books":3,"tracks":10}"""
                else -> """{"ok":false}"""
            }
        }
        base = "http://127.0.0.1:${server.port}/"
    }

    @After
    fun tearDown() {
        server.close()
    }

    @Test
    fun `书库索引能解析出中文书名和章节`() = runBlocking {
        val library = api.fetchLibrary(base)
        assertEquals("/mnt/audiobooks", library.root)
        assertNull(library.error)
        assertEquals(1, library.books.size)

        val book = library.books.first()
        assertEquals("三体", book.id)
        assertEquals("三体", book.title)
        assertEquals("三体/cover.jpg", book.cover)
        assertEquals(2, book.tracks.size)
        assertEquals("三体/01 地球往事.mp3", book.tracks[0].path)
    }

    @Test
    fun `meta 用书籍 id 的十六进制做键`() = runBlocking {
        val meta = api.fetchMeta(base)
        val record = meta[Hex.encode("net:三体")]
        assertNotNull(record)
        assertEquals("三体（典藏版）", record!!.title)
        assertEquals(3, record.palette)
        assertEquals("aGVsbG8=", record.coverBase64)
    }

    @Test
    fun `进度接口解析 index time done`() = runBlocking {
        val progress = api.fetchProgress(base)
        val record = progress[Hex.encode("net:三体")]
        assertNotNull(record)
        assertEquals(1, record!!.index)
        assertEquals(123.45, record.time, 0.001)
        assertEquals(listOf(0), record.done)
        assertEquals(1700000000000L, record.updatedAt)
    }

    @Test
    fun `推送进度使用服务端要的 form 字段`() = runBlocking {
        val record = Progress(index = 2, time = 12.3, done = listOf(0, 1), updatedAt = 1700000000123L)
        assertTrue(api.pushProgress(base, "net:三体", record))

        assertEquals(
            "b=6e65743ae4b889e4bd93&i=2&t=12.30&d=0,1&u=1700000000123",
            captured["POST /cgi-ts/progress"],
        )
    }

    @Test
    fun `合集接口解析 data 数组`() = runBlocking {
        val collections = api.fetchCollections(base)
        assertEquals(1, collections.size)
        assertEquals("科幻", collections[0].name)
        assertEquals(listOf("net:三体"), collections[0].bookIds)
    }

    @Test
    fun `重新扫描返回书数与章节数`() = runBlocking {
        assertEquals(3 to 10, api.rescan(base))
    }

    @Test
    fun `probe 能识别听书服务`() = runBlocking {
        assertTrue(api.probe(base))
    }

    @Test
    fun `推送合集使用 c= 表单字段`() = runBlocking {
        val list = listOf(
            Collection("c1", "科幻", listOf("net:三体"), 1L, 2L)
        )
        assertTrue(api.pushCollections(base, list))
        val body = captured["POST /cgi-ts/collections"].orEmpty()
        assertTrue(body.startsWith("c="))
        val decoded = java.net.URLDecoder.decode(body.substring(2), "UTF-8")
        val arr = org.json.JSONArray(decoded)
        assertEquals(1, arr.length())
        assertEquals("科幻", arr.getJSONObject(0).getString("name"))
        assertEquals("net:三体", arr.getJSONObject(0).getJSONArray("bookIds").getString(0))
    }

    @Test
    fun `推送暂停记录带 items 和删除墓碑`() = runBlocking {
        val mark = PauseMark("pm-1", "net:三体", "三体", 2, "红岸之谜", 12.5, "pause", 1000L, "app")
        assertTrue(api.pushPauseMarks(base, listOf(mark), mapOf("pm-old" to 999L)))
        val body = org.json.JSONObject(captured["POST /cgi-ts/pausemarks"].orEmpty())
        val arr = body.getJSONArray("items")
        assertEquals(1, arr.length())
        assertEquals("pm-1", arr.getJSONObject(0).getString("id"))
        assertEquals("pause", arr.getJSONObject(0).getString("reason"))
        assertEquals("app", arr.getJSONObject(0).getString("source"))
        assertEquals(999L, body.getJSONObject("removed").getLong("pm-old"))
    }

    @Test
    fun `拉取暂停记录带删除墓碑`() = runBlocking {
        val snapshot = api.fetchPauseMarks(base)
        assertEquals(1, snapshot.items.size)
        assertEquals("pm-1", snapshot.items[0].id)
        assertEquals("net:三体", snapshot.items[0].bookId)
        assertEquals(777L, snapshot.removed["pm-gone"])
    }

    @Test
    fun `推送 meta 带 hex id 和 base64 封面`() = runBlocking {
        assertTrue(
            api.pushMeta(
                base = base,
                bookId = "net:三体",
                title = "三体（典藏版）",
                description = "文革如火如荼",
                palette = 3,
                coverBytes = "hello".toByteArray(),
                coverType = "image/jpeg",
            )
        )
        val body = captured["POST /cgi-ts/meta"].orEmpty()
        val json = org.json.JSONObject(body)
        assertEquals("6e65743ae4b889e4bd93", json.getString("id"))
        assertEquals("三体（典藏版）", json.getString("title"))
        assertEquals(3, json.getInt("palette"))
        assertEquals("aGVsbG8=", json.getString("cover"))
        assertEquals("image/jpeg", json.getString("coverType"))
    }

    @Test
    fun `上传文件走 manage upload`() = runBlocking {
        val temp = java.io.File.createTempFile("tingshu-up", ".mp3")
        temp.writeText("hello-audio")
        try {
            assertEquals(temp.length(), api.uploadFile(base, "三体/01 地球往事.mp3", temp))
            assertEquals("hello-audio", captured["POST /cgi-ts/manage"])
        } finally {
            temp.delete()
        }
    }

    @Test
    fun `删除书籍`() = runBlocking {
        assertTrue(api.deleteBook(base, "三体"))
    }

    /* ---------------- v2 接口（新服务端） ---------------- */

    /** 模拟新服务端：bootstrap + meta v2 + /covers。 */
    private fun v2Server(): TinyHttpServer = TinyHttpServer { method, path, _ ->
        when {
            path.contains("/cgi-ts/bootstrap") -> BOOTSTRAP
            path.startsWith("/covers/") -> """{"ok":true,"coverUrl":"$path?v=1"}"""
            path.contains("/cgi-ts/meta") ->
                if (method == "POST") """{"ok":true,"coverUrl":null}""" else META_V2
            else -> """{"ok":false}"""
        }
    }

    @Test
    fun `meta v2 用 coverUrl 而不是 base64`() = runBlocking {
        val v2 = v2Server()
        try {
            val meta = api.fetchMeta("http://127.0.0.1:${v2.port}/")
            val record = meta[Hex.encode("net:三体")]
            assertNotNull(record)
            assertNull(record!!.coverBase64)
            assertEquals("/covers/6e65743ae4b889e4bd93?v=1700000000000", record.coverUrl)
            assertEquals("三体（典藏版）", record.title)
        } finally {
            v2.close()
        }
    }

    @Test
    fun `v2 能力探测认 bootstrap`() = runBlocking {
        val v2 = v2Server()
        try {
            assertTrue(api.supportsV2("http://127.0.0.1:${v2.port}/"))
        } finally {
            v2.close()
        }
        // 老服务端（默认 fixture）没有 bootstrap
        assertTrue(!api.supportsV2(base))
    }

    @Test
    fun `v2 保存只改文字不带封面`() = runBlocking {
        val v2 = v2Server()
        try {
            val b = "http://127.0.0.1:${v2.port}/"
            assertTrue(
                api.pushMeta(
                    base = b,
                    bookId = "net:三体",
                    title = "新书名",
                    description = "新简介",
                    palette = 3,
                    coverBytes = "hello".toByteArray(),
                    coverType = "image/jpeg",
                    coverIntent = CoverIntent.KEEP,
                )
            )
            val metaTarget = v2.targets.keys.firstOrNull { it.startsWith("POST /cgi-ts/meta") }
            assertNotNull("应该写文本字段", metaTarget)
            assertTrue("应该带 format=2：$metaTarget", metaTarget!!.contains("format=2"))

            val body = org.json.JSONObject(v2.targets[metaTarget].orEmpty())
            assertEquals("新书名", body.getString("title"))
            assertEquals("新简介", body.getString("desc"))
            assertTrue("不应该带封面 base64", !body.has("cover"))
            assertTrue("封面没动不该带 coverAction", !body.has("coverAction"))
            assertTrue("KEEP 不该上传封面", v2.targets.keys.none { it.startsWith("PUT /covers/") })
        } finally {
            v2.close()
        }
    }

    @Test
    fun `v2 保存新封面先 PUT 再写文本`() = runBlocking {
        val v2 = v2Server()
        try {
            val b = "http://127.0.0.1:${v2.port}/"
            assertTrue(
                api.pushMeta(
                    base = b,
                    bookId = "net:三体",
                    title = "书名",
                    description = "",
                    palette = null,
                    coverBytes = "hello".toByteArray(),
                    coverType = "image/png",
                    coverIntent = CoverIntent.SET,
                )
            )
            val putKey = v2.targets.keys.firstOrNull { it.startsWith("PUT /covers/") }
            assertNotNull("应该 PUT 封面", putKey)
            assertEquals("hello", v2.targets[putKey!!])

            val metaTarget = v2.targets.keys.firstOrNull { it.startsWith("POST /cgi-ts/meta") }
            assertNotNull("应该写文本字段", metaTarget)
            val body = org.json.JSONObject(v2.targets[metaTarget!!].orEmpty())
            assertTrue("文本里不该再带封面", !body.has("cover"))
            assertTrue("换封面时不该带 coverAction", !body.has("coverAction"))
        } finally {
            v2.close()
        }
    }

    @Test
    fun `v2 放弃封面带 coverAction clear`() = runBlocking {
        val v2 = v2Server()
        try {
            val b = "http://127.0.0.1:${v2.port}/"
            assertTrue(
                api.pushMeta(
                    base = b,
                    bookId = "net:三体",
                    title = "书名",
                    description = "",
                    palette = null,
                    coverBytes = null,
                    coverType = null,
                    coverIntent = CoverIntent.CLEAR,
                )
            )
            val metaTarget = v2.targets.keys.firstOrNull { it.startsWith("POST /cgi-ts/meta") }
            assertNotNull("应该写文本字段", metaTarget)
            val body = org.json.JSONObject(v2.targets[metaTarget!!].orEmpty())
            assertEquals("clear", body.getString("coverAction"))
            assertTrue("不该带封面 base64", !body.has("cover"))
            assertTrue("放弃封面不该 PUT", v2.targets.keys.none { it.startsWith("PUT /covers/") })
        } finally {
            v2.close()
        }
    }

    @Test
    fun `老服务端保存仍走整包 POST`() = runBlocking {
        assertTrue(!api.supportsV2(base))
        assertTrue(
            api.pushMeta(
                base = base,
                bookId = "net:三体",
                title = "书名",
                description = "简介",
                palette = 1,
                coverBytes = "hello".toByteArray(),
                coverType = "image/jpeg",
            )
        )
        val metaTarget = server.targets.keys.firstOrNull { it.startsWith("POST /cgi-ts/meta") }
        assertNotNull("应该整包 POST", metaTarget)
        assertTrue("老服务端不该带 format=2：$metaTarget", !metaTarget!!.contains("format=2"))
        val body = org.json.JSONObject(server.targets[metaTarget].orEmpty())
        assertEquals("aGVsbG8=", body.getString("cover"))
    }

    @Test
    fun `封面字节能下载`() = runBlocking {
        val v2 = TinyHttpServer { _, path, _ ->
            if (path.startsWith("/covers/")) "cover-bytes" else """{"ok":false}"""
        }
        try {
            val bytes = api.fetchCoverBytes("http://127.0.0.1:${v2.port}/", "/covers/abc?v=1")
            assertNotNull(bytes)
            assertEquals("cover-bytes", String(bytes!!, Charsets.UTF_8))
        } finally {
            v2.close()
        }
    }

    private companion object {
        const val LIBRARY = """
            {"generated":1700000000,"root":"/mnt/audiobooks","books":[
              {"id":"三体","title":"三体","cover":"三体/cover.jpg","tracks":[
                {"title":"01 地球往事","path":"三体/01 地球往事.mp3"},
                {"title":"02 红岸之谜","path":"三体/02 红岸之谜.mp3"}
              ]}
            ]}
        """

        const val META = """
            {"ok":true,"items":{"6e65743ae4b889e4bd93":{
              "id":"6e65743ae4b889e4bd93","title":"三体（典藏版）","desc":"文化大革命如火如荼",
              "palette":3,"cover":"aGVsbG8=","coverType":"image/png","updatedAt":1700000000000
            }}}
        """

        const val META_V2 = """
            {"ok":true,"items":{"6e65743ae4b889e4bd93":{
              "id":"6e65743ae4b889e4bd93","title":"三体（典藏版）","desc":"文化大革命如火如荼",
              "palette":3,"coverUrl":"/covers/6e65743ae4b889e4bd93?v=1700000000000",
              "coverType":"image/png","updatedAt":1700000000000
            }}}
        """

        const val BOOTSTRAP = """
            {"ok":true,"user":"admin","role":"admin",
             "versions":{"lib":"lib-1","meta":"meta-1","cols":"cols-1","progress":1,"pausemarks":1,"layout":1},
             "progress":{"ok":true,"items":{}},"collections":[],
             "pausemarks":{"items":[],"removed":{}},"layout":{"columns":3}}
        """

        const val PROGRESS = """
            {"ok":true,"items":{"6e65743ae4b889e4bd93":{
              "index":1,"time":123.45,"done":[0],"updatedAt":1700000000000
            }}}
        """

        const val COLLECTIONS = """
            {"ok":true,"data":[{"id":"c1","name":"科幻","bookIds":["net:三体"],"createdAt":1,"updatedAt":2}]}
        """

        const val PAUSEMARKS = """
            {"ok":true,"items":[{"id":"pm-1","bookId":"net:三体","bookTitle":"三体","index":2,
              "trackTitle":"红岸之谜","time":12.5,"reason":"pause","createdAt":1000,"source":"app"}],
             "removed":{"pm-gone":777}}
        """
    }
}

/** 只支持一个请求一个连接的极简 HTTP 服务，够测试用。 */
private class TinyHttpServer(
    private val handler: (method: String, path: String, body: String) -> String,
) : AutoCloseable {

    private val socket = ServerSocket(0, 50, InetAddress.getByName("127.0.0.1"))
    val port: Int get() = socket.localPort

    /** 记录完整请求目标（含查询串）与请求体，用来断言 format=2 之类的参数。 */
    val targets = ConcurrentHashMap<String, String>()

    private val thread = Thread {
        while (!socket.isClosed) {
            try {
                socket.accept().use { client ->
                    client.soTimeout = 3000
                    val input = client.getInputStream().buffered()
                    val requestLine = readLine(input) ?: return@use
                    val parts = requestLine.split(" ")
                    val method = parts.getOrElse(0) { "GET" }
                    val target = parts.getOrElse(1) { "/" }
                    val path = target.substringBefore('?')

                    var contentLength = 0
                    while (true) {
                        val line = readLine(input) ?: break
                        if (line.isEmpty()) break
                        if (line.startsWith("Content-Length:", ignoreCase = true)) {
                            contentLength = line.substringAfter(':').trim().toIntOrNull() ?: 0
                        }
                    }

                    val bodyBytes = ByteArray(contentLength)
                    var read = 0
                    while (read < contentLength) {
                        val n = input.read(bodyBytes, read, contentLength - read)
                        if (n < 0) break
                        read += n
                    }

                    targets["$method $target"] = String(bodyBytes, 0, read, Charsets.UTF_8)
                    val payload = handler(method, path, String(bodyBytes, 0, read, Charsets.UTF_8))
                    val bytes = payload.toByteArray(Charsets.UTF_8)
                    val header = buildString {
                        append("HTTP/1.1 200 OK\r\n")
                        append("Content-Type: application/json; charset=utf-8\r\n")
                        append("Content-Length: ${bytes.size}\r\n")
                        append("Connection: close\r\n\r\n")
                    }
                    client.getOutputStream().apply {
                        write(header.toByteArray(Charsets.US_ASCII))
                        write(bytes)
                        flush()
                    }
                }
            } catch (t: Throwable) {
                if (socket.isClosed) break
            }
        }
    }.apply {
        isDaemon = true
        start()
    }

    override fun close() {
        runCatching { socket.close() }
    }

    private fun readLine(input: InputStream): String? {
        val sb = StringBuilder()
        while (true) {
            val c = input.read()
            if (c < 0) return if (sb.isEmpty()) null else sb.toString()
            if (c == '\n'.code) break
            if (c != '\r'.code) sb.append(c.toChar())
        }
        return sb.toString()
    }
}
