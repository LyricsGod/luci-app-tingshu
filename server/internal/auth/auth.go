// Package auth 实现与旧 CGI 完全兼容的密码校验（SHA-512 crypt）和会话管理。
//
// 旧实现用 `openssl passwd -6 -salt <salt> <password>` 生成哈希，
// 形如 $6$[rounds=N$]salt$hash。这里用纯 Go 复现同一算法，
// 这样新服务不需要 openssl，同时旧账号文件可以原样继续用。
package auth

import (
	"crypto/rand"
	"crypto/sha512"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
)

const (
	// DefaultRounds 与 openssl passwd -6 / glibc 默认值一致。
	DefaultRounds = 5000
	// maxSaltLen 是 glibc 对 salt 的截断长度。
	maxSaltLen = 16
	// TokenLen 是会话 token 的十六进制长度（32 字节随机数）。
	TokenLen = 64
)

var b64Alphabet = []byte("./0123456789ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz")

// b64From24 按 crypt(3) 的顺序输出 n 个字符：取 w 的低 6 位起，逐次右移。
func b64From24(b2, b1, b0 byte, n int) string {
	w := uint32(b2)<<16 | uint32(b1)<<8 | uint32(b0)
	out := make([]byte, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, b64Alphabet[w&0x3f])
		w >>= 6
	}
	return string(out)
}

func cycle(src []byte, n int) []byte {
	out := make([]byte, n)
	for i := 0; i < n; i++ {
		out[i] = src[i%len(src)]
	}
	return out
}

// CryptSHA512 计算 $6$ 格式哈希，salt 会被截断到 16 字符。
func CryptSHA512(password, salt string, rounds int) string {
	if rounds <= 0 {
		rounds = DefaultRounds
	}
	if len(salt) > maxSaltLen {
		salt = salt[:maxSaltLen]
	}
	key := []byte(password)
	saltB := []byte(salt)
	keyLen := len(key)
	saltLen := len(saltB)

	// 摘要 B = SHA512(key || salt || key)
	bh := sha512.New()
	bh.Write(key)
	bh.Write(saltB)
	bh.Write(key)
	digestB := bh.Sum(nil)

	// 摘要 A = SHA512(key || salt)，再按 key 长度混入 B 与 key
	ah := sha512.New()
	ah.Write(key)
	ah.Write(saltB)
	// key 每满 64 字节补一整块 B，剩下多少补多少（cnt 是余数）
	cnt := keyLen
	for ; cnt > 64; cnt -= 64 {
		ah.Write(digestB)
	}
	if cnt > 0 {
		ah.Write(digestB[:cnt])
	}
	for c := keyLen; c > 0; c >>= 1 {
		if c&1 != 0 {
			ah.Write(digestB)
		} else {
			ah.Write(key)
		}
	}
	digestA := ah.Sum(nil)

	// 摘要 DP = SHA512(key 重复 keyLen 次)，P 为其循环取 keyLen 字节
	dph := sha512.New()
	for i := 0; i < keyLen; i++ {
		dph.Write(key)
	}
	digestDP := dph.Sum(nil)
	seqP := cycle(digestDP, keyLen)

	// 摘要 DS = SHA512(salt 重复 16 + A[0] 次)，S 为其循环取 saltLen 字节
	dsh := sha512.New()
	for i := 0; i < 16+int(digestA[0]); i++ {
		dsh.Write(saltB)
	}
	digestDS := dsh.Sum(nil)
	seqS := cycle(digestDS, saltLen)

	// 反复迭代 rounds 轮
	for i := 0; i < rounds; i++ {
		h := sha512.New()
		if i&1 != 0 {
			h.Write(seqP)
		} else {
			h.Write(digestA)
		}
		if i%3 != 0 {
			h.Write(seqS)
		}
		if i%7 != 0 {
			h.Write(seqP)
		}
		if i&1 != 0 {
			h.Write(digestA)
		} else {
			h.Write(seqP)
		}
		digestA = h.Sum(nil)
	}

	var sb strings.Builder
	sb.Grow(120)
	if rounds != DefaultRounds {
		sb.WriteString(fmt.Sprintf("$6$rounds=%d$", rounds))
	} else {
		sb.WriteString("$6$")
	}
	sb.WriteString(salt)
	sb.WriteByte('$')

	// 输出字节顺序严格按 glibc / Drepper 规范
	order := [][3]int{
		{0, 21, 42}, {22, 43, 1}, {44, 2, 23}, {3, 24, 45}, {25, 46, 4},
		{47, 5, 26}, {6, 27, 48}, {28, 49, 7}, {50, 8, 29}, {9, 30, 51},
		{31, 52, 10}, {53, 11, 32}, {12, 33, 54}, {34, 55, 13}, {56, 14, 35},
		{15, 36, 57}, {37, 58, 16}, {59, 17, 38}, {18, 39, 60}, {40, 61, 19},
		{62, 20, 41},
	}
	for _, o := range order {
		sb.WriteString(b64From24(digestA[o[0]], digestA[o[1]], digestA[o[2]], 4))
	}
	sb.WriteString(b64From24(0, 0, digestA[63], 2))
	return sb.String()
}

// NewSalt 生成 16 位十六进制 salt。
func NewSalt() (string, error) {
	buf := make([]byte, 8)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

// HashPassword 生成 $6$ 哈希（rounds 取默认值）。
func HashPassword(password, salt string) string {
	return CryptSHA512(password, salt, DefaultRounds)
}

// VerifyPassword 校验明文密码与存储的 $6$ 哈希是否匹配。
func VerifyPassword(stored, password string) bool {
	salt, rounds, hash, ok := parseStored(stored)
	if !ok {
		return false
	}
	got := CryptSHA512(password, salt, rounds)
	// 只比较哈希主体：salt 超过 16 位时会被截断，前缀段不保证逐字相同。
	return subtle.ConstantTimeCompare([]byte(lastField(got)), []byte(hash)) == 1
}

func lastField(s string) string {
	if i := strings.LastIndexByte(s, '$'); i >= 0 {
		return s[i+1:]
	}
	return s
}

// parseStored 拆出 salt / rounds / hash。
func parseStored(stored string) (salt string, rounds int, hash string, ok bool) {
	if !strings.HasPrefix(stored, "$6$") {
		return "", 0, "", false
	}
	parts := strings.Split(stored, "$")
	switch len(parts) {
	case 4: // ["", "6", salt, hash]
		return parts[2], DefaultRounds, parts[3], parts[2] != "" && parts[3] != ""
	case 5: // ["", "6", "rounds=N", salt, hash]
		if !strings.HasPrefix(parts[2], "rounds=") {
			return "", 0, "", false
		}
		n, err := strconv.Atoi(strings.TrimPrefix(parts[2], "rounds="))
		if err != nil || n <= 0 {
			return "", 0, "", false
		}
		return parts[3], n, parts[4], parts[3] != "" && parts[4] != ""
	default:
		return "", 0, "", false
	}
}

// ---- 会话 ----

// Session 是一次登录会话。
type Session struct {
	User    string
	Role    string
	Expires int64 // Unix 秒
}

// Sessions 是内存态会话表，同时把会话镜像到磁盘，兼容旧实现与重启后免登录。
type Sessions struct {
	mu      sync.RWMutex
	items   map[string]Session
	dir     string
	ttl     time.Duration
	persist bool
}

// NewSessions 创建会话表；dir 为空则只放内存。
func NewSessions(dir string, ttl time.Duration) *Sessions {
	return &Sessions{items: make(map[string]Session), dir: dir, ttl: ttl, persist: dir != ""}
}

// Load 从磁盘恢复未过期会话（旧 CGI 写的三行文本格式）。
func (s *Sessions) Load() {
	if s.dir == "" {
		return
	}
	entries, err := fsutil.ReadDirNames(s.dir)
	if err != nil {
		return
	}
	now := time.Now().Unix()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, name := range entries {
		if !IsToken(name) {
			continue
		}
		blob, err := os.ReadFile(filepath.Join(s.dir, name))
		if err != nil {
			continue
		}
		lines := strings.Split(strings.TrimRight(string(blob), "\n"), "\n")
		if len(lines) < 3 {
			continue
		}
		exp, err := strconv.ParseInt(strings.TrimSpace(lines[2]), 10, 64)
		if err != nil || exp <= now {
			continue
		}
		s.items[name] = Session{User: strings.TrimSpace(lines[0]), Role: strings.TrimSpace(lines[1]), Expires: exp}
	}
}

// Create 新建会话，返回 token。
func (s *Sessions) Create(user, role string) (string, error) {
	buf := make([]byte, 32)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	token := hex.EncodeToString(buf)
	exp := time.Now().Add(s.ttl).Unix()

	s.mu.Lock()
	s.items[token] = Session{User: user, Role: role, Expires: exp}
	s.mu.Unlock()

	if s.persist {
		_ = fsutil.EnsureDir(s.dir, 0o700)
		_ = fsutil.WriteAtomic(filepath.Join(s.dir, token),
			[]byte(fmt.Sprintf("%s\n%s\n%d\n", user, role, exp)), 0o600)
	}
	return token, nil
}

// Get 取会话，过期自动删除。
func (s *Sessions) Get(token string) (Session, bool) {
	if !IsToken(token) {
		return Session{}, false
	}
	s.mu.RLock()
	sess, ok := s.items[token]
	s.mu.RUnlock()
	if !ok {
		return Session{}, false
	}
	if sess.Expires <= time.Now().Unix() {
		s.Delete(token)
		return Session{}, false
	}
	return sess, true
}

// Delete 删除单个会话。
func (s *Sessions) Delete(token string) {
	s.mu.Lock()
	_, existed := s.items[token]
	delete(s.items, token)
	s.mu.Unlock()
	if existed && s.persist {
		_ = os.Remove(filepath.Join(s.dir, token))
	}
}

// DeleteForUser 删除某用户的全部会话（改密码 / 删账号时用）。
func (s *Sessions) DeleteForUser(user string) {
	s.mu.Lock()
	var tokens []string
	for t, sess := range s.items {
		if sess.User == user {
			tokens = append(tokens, t)
		}
	}
	for _, t := range tokens {
		delete(s.items, t)
	}
	s.mu.Unlock()
	if s.persist {
		for _, t := range tokens {
			_ = os.Remove(filepath.Join(s.dir, t))
		}
	}
}

// Sweep 清理过期会话。
func (s *Sessions) Sweep() {
	now := time.Now().Unix()
	s.mu.Lock()
	var expired []string
	for t, sess := range s.items {
		if sess.Expires <= now {
			expired = append(expired, t)
		}
	}
	for _, t := range expired {
		delete(s.items, t)
	}
	s.mu.Unlock()
	if s.persist {
		for _, t := range expired {
			_ = os.Remove(filepath.Join(s.dir, t))
		}
	}
}

// IsToken 校验 token 形态：64 位十六进制。
func IsToken(s string) bool {
	if len(s) != TokenLen {
		return false
	}
	for i := 0; i < len(s); i++ {
		c := s[i]
		if !(c >= '0' && c <= '9' || c >= 'a' && c <= 'f' || c >= 'A' && c <= 'F') {
			return false
		}
	}
	return true
}

// ErrBadName 表示用户名不合法。
var ErrBadName = errors.New("用户名只能包含字母、数字、下划线和横线（1-32 位）")

// ValidUserName 与旧实现 ts_safe_name 保持一致。
func ValidUserName(name string) bool {
	if len(name) < 1 || len(name) > 32 {
		return false
	}
	for i := 0; i < len(name); i++ {
		c := name[i]
		if !(c >= 'A' && c <= 'Z' || c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '_' || c == '-') {
			return false
		}
	}
	return true
}

// ValidRole 只允许 admin / user。
func ValidRole(role string) bool { return role == "admin" || role == "user" }

// ValidPassword 与旧实现一致：6-128 位可见字符。
func ValidPassword(pw string) bool {
	if len(pw) < 6 || len(pw) > 128 {
		return false
	}
	for i := 0; i < len(pw); i++ {
		if pw[i] < 0x20 || pw[i] > 0x7e {
			return false
		}
	}
	return true
}
