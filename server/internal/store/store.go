// Package store 维护听书的全部可变状态：账号、会话、进度、合集、暂停记录、布局、书籍元数据。
//
// 设计要点：
//   - 读路径全部走内存，避免旧 CGI 每个请求重新扫目录、逐个 cat 文件；
//   - 写路径先改内存并打脏标记，由后台 flusher 去抖落盘，减少对 overlay 闪存的写入；
//   - 磁盘格式与旧 shell 实现保持一致（account / progress/*.json / collections.json 等），
//     方便随时回滚到旧 ipk。
package store

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/auth"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/config"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/fsutil"
)

// 与旧 CGI 的返回码一一对应。
var (
	ErrNameInvalid  = errors.New("用户名只能包含字母、数字、下划线和横线（1-32 位）")
	ErrUserExists   = errors.New("用户名已存在")
	ErrBadPassword  = errors.New("密码至少 6 位")
	ErrBadRole      = errors.New("角色只能是 admin 或 user")
	ErrWriteFailed  = errors.New("写入失败")
	ErrUserNotFound = errors.New("用户不存在")
)

// Account 是一个账号（对应 users/<name>/account）。
type Account struct {
	Name    string
	Role    string
	Salt    string
	Hash    string
	Created int64
}

// Progress 是一本书的播放进度，字段顺序与旧实现写出的 JSON 一致。
type Progress struct {
	Index     int     `json:"index"`
	Time      float64 `json:"time"`
	Done      []int   `json:"done"`
	UpdatedAt int64   `json:"updatedAt"`
}

// MetaItem 是一本书的元数据。Raw 保留原始 JSON（含 base64 封面）以兼容旧客户端，
// 小字段单独解析出来给 v2 接口用，封面另外落成文件。
type MetaItem struct {
	ID        string
	Raw       json.RawMessage
	Title     string
	Desc      string
	Palette   *int
	UpdatedAt int64
	HasCover  bool
	CoverType string
	CoverPath string
}

// MetaV2 是不含封面字节的精简元数据。
type MetaV2 struct {
	Title     string `json:"title"`
	Desc      string `json:"desc"`
	Palette   *int   `json:"palette"`
	CoverURL  string `json:"coverUrl,omitempty"`
	CoverType string `json:"coverType,omitempty"`
	UpdatedAt int64  `json:"updatedAt"`
}

type userState struct {
	acc         Account
	progress    map[string]Progress
	collections json.RawMessage // nil 表示没有文件
	pausemarks  json.RawMessage // 已归一化为 {"items":…,"removed":…}
	layout      json.RawMessage // nil 表示没有文件

	dirtyProgress map[string]bool
	dirtyCols     bool
	dirtyPM       bool
	dirtyLayout   bool
	gen           uint64

	revProgress uint64
	revCols     uint64
	revPM       uint64
	revLayout   uint64
	colsTag     string
}

// Store 是状态容器。
type Store struct {
	cfg      config.Config
	sessions *auth.Sessions

	mu       sync.RWMutex
	users    map[string]*userState
	meta     map[string]*MetaItem
	metaRev  uint64
	metaTag  string
	usersRev uint64

	flushMu sync.Mutex
}

// New 初始化目录并把磁盘上的数据读进内存。
func New(cfg config.Config) (*Store, error) {
	s := &Store{
		cfg:      cfg,
		sessions: auth.NewSessions(cfg.SessionsDir, cfg.SessionTTL),
		users:    make(map[string]*userState),
		meta:     make(map[string]*MetaItem),
	}
	_ = fsutil.EnsureDir(cfg.DataDir, 0o755)
	_ = fsutil.EnsureDir(cfg.UsersDir, 0o700)
	_ = fsutil.EnsureDir(cfg.MetaDir, 0o755)
	_ = fsutil.EnsureDir(cfg.DurationsDir, 0o755)
	_ = fsutil.EnsureDir(cfg.IndexDir, 0o755)
	_ = fsutil.EnsureDir(cfg.CoversDir, 0o755)
	_ = fsutil.EnsureDir(cfg.SessionsDir, 0o700)

	if err := s.Reload(); err != nil {
		return nil, err
	}
	s.sessions.Load()
	return s, nil
}

// Sessions 暴露会话表。
func (s *Store) Sessions() *auth.Sessions { return s.sessions }

// Cfg 返回配置。
func (s *Store) Cfg() config.Config { return s.cfg }

func (s *Store) userDir(name string) string { return filepath.Join(s.cfg.UsersDir, name) }

// Reload 从磁盘重建全部内存状态（启动时、以及备份恢复之后调用）。
func (s *Store) Reload() error {
	users := make(map[string]*userState)
	meta := make(map[string]*MetaItem)

	names, err := fsutil.ReadDirNames(s.cfg.UsersDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, name := range names {
		if !auth.ValidUserName(name) {
			continue
		}
		acc, ok := readAccount(filepath.Join(s.userDir(name), "account"), name)
		if !ok {
			continue
		}
		u := &userState{acc: acc, progress: make(map[string]Progress)}
		loadProgress(u, filepath.Join(s.userDir(name), "progress"))
		u.collections = readRaw(filepath.Join(s.userDir(name), "collections.json"))
		u.pausemarks = normalizePauseMarks(readRaw(filepath.Join(s.userDir(name), "pausemarks.json")))
		u.layout = readRaw(filepath.Join(s.userDir(name), "layout.json"))
		u.colsTag = tagOf(u.collections)
		users[name] = u
	}

	metaNames, err := fsutil.ReadDirNames(s.cfg.MetaDir)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	for _, fn := range metaNames {
		if !strings.HasSuffix(fn, ".json") {
			continue
		}
		id := strings.TrimSuffix(fn, ".json")
		if !fsutil.IsHex(id) {
			continue
		}
		raw := readRaw(filepath.Join(s.cfg.MetaDir, fn))
		if len(raw) == 0 {
			continue
		}
		item := parseMetaItem(id, raw)
		s.ensureCoverFile(item)
		meta[id] = item
	}

	s.mu.Lock()
	s.users = users
	s.meta = meta
	s.metaRev++
	s.metaTag = metaTag(meta)
	s.usersRev++
	s.mu.Unlock()
	return nil
}

// ---- 账号 ----

func readAccount(path, name string) (Account, bool) {
	blob, err := os.ReadFile(path)
	if err != nil {
		return Account{}, false
	}
	acc := Account{Name: name, Role: "user"}
	for _, line := range strings.Split(string(blob), "\n") {
		k, v, ok := strings.Cut(strings.TrimSpace(line), "=")
		if !ok {
			continue
		}
		switch k {
		case "role":
			acc.Role = v
		case "salt":
			acc.Salt = v
		case "hash":
			acc.Hash = v
		case "created":
			if n, err := strconv.ParseInt(v, 10, 64); err == nil {
				acc.Created = n
			}
		}
	}
	if acc.Hash == "" || !auth.ValidRole(acc.Role) {
		return Account{}, false
	}
	return acc, true
}

func writeAccount(path string, acc Account) error {
	var sb strings.Builder
	fmt.Fprintf(&sb, "role=%s\n", acc.Role)
	fmt.Fprintf(&sb, "salt=%s\n", acc.Salt)
	fmt.Fprintf(&sb, "hash=%s\n", acc.Hash)
	fmt.Fprintf(&sb, "created=%d\n", acc.Created)
	return fsutil.WriteAtomic(path, []byte(sb.String()), 0o600)
}

// UserCount 返回账号数。
func (s *Store) UserCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return len(s.users)
}

// AdminCount 返回管理员数。
func (s *Store) AdminCount() int {
	s.mu.RLock()
	defer s.mu.RUnlock()
	n := 0
	for _, u := range s.users {
		if u.acc.Role == "admin" {
			n++
		}
	}
	return n
}

// UserExists 判断账号是否存在。
func (s *Store) UserExists(name string) bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	_, ok := s.users[name]
	return ok
}

// Role 返回角色（不存在返回空串）。
func (s *Store) Role(name string) string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u, ok := s.users[name]; ok {
		return u.acc.Role
	}
	return ""
}

// CheckPassword 校验密码。
func (s *Store) CheckPassword(name, password string) bool {
	s.mu.RLock()
	u, ok := s.users[name]
	var hash string
	if ok {
		hash = u.acc.Hash
	}
	s.mu.RUnlock()
	if !ok {
		// 账号不存在也走一遍哈希，避免通过响应时间区分用户是否存在
		auth.CryptSHA512(password, "0123456789abcdef", auth.DefaultRounds)
		return false
	}
	return auth.VerifyPassword(hash, password)
}

// CreateUser 新建账号，错误语义与旧 CGI 一致。
func (s *Store) CreateUser(name, password, role string) error {
	if !auth.ValidUserName(name) {
		return ErrNameInvalid
	}
	if !auth.ValidPassword(password) {
		return ErrBadPassword
	}
	if !auth.ValidRole(role) {
		return ErrBadRole
	}

	s.mu.Lock()
	if _, ok := s.users[name]; ok {
		s.mu.Unlock()
		return ErrUserExists
	}
	s.mu.Unlock()

	home := s.userDir(name)
	if err := os.MkdirAll(filepath.Join(home, "progress"), 0o700); err != nil {
		return ErrWriteFailed
	}
	salt, err := auth.NewSalt()
	if err != nil {
		return ErrWriteFailed
	}
	acc := Account{Name: name, Role: role, Salt: salt, Hash: auth.HashPassword(password, salt), Created: time.Now().Unix()}
	if err := writeAccount(filepath.Join(home, "account"), acc); err != nil {
		return ErrWriteFailed
	}
	_ = os.Chmod(home, 0o700)

	s.mu.Lock()
	s.users[name] = &userState{acc: acc, progress: make(map[string]Progress), colsTag: tagOf(nil)}
	s.usersRev++
	s.mu.Unlock()
	return nil
}

// SetPassword 改密码；revoke 为 true 时踢掉该用户的全部会话（管理员重置密码）。
func (s *Store) SetPassword(name, password string, revoke bool) error {
	if !auth.ValidPassword(password) {
		return ErrBadPassword
	}
	s.mu.Lock()
	u, ok := s.users[name]
	if !ok {
		s.mu.Unlock()
		return ErrUserNotFound
	}
	acc := u.acc
	s.mu.Unlock()

	salt, err := auth.NewSalt()
	if err != nil {
		return ErrWriteFailed
	}
	acc.Salt = salt
	acc.Hash = auth.HashPassword(password, salt)
	if err := writeAccount(filepath.Join(s.userDir(name), "account"), acc); err != nil {
		return ErrWriteFailed
	}

	s.mu.Lock()
	if cur, ok := s.users[name]; ok {
		cur.acc = acc
	}
	s.mu.Unlock()
	if revoke {
		s.sessions.DeleteForUser(name)
	}
	return nil
}

// DeleteUser 删除账号及其全部数据。
func (s *Store) DeleteUser(name string) error {
	if !auth.ValidUserName(name) {
		return ErrNameInvalid
	}
	s.mu.Lock()
	_, ok := s.users[name]
	if ok {
		delete(s.users, name)
		s.usersRev++
	}
	s.mu.Unlock()
	if !ok {
		return ErrUserNotFound
	}
	s.sessions.DeleteForUser(name)
	if err := os.RemoveAll(s.userDir(name)); err != nil {
		return ErrWriteFailed
	}
	return nil
}

// MigrateLegacy 把单用户时代的旧数据迁到新管理员名下（与 ts_migrate_legacy 一致）。
func (s *Store) MigrateLegacy(name string) {
	home := s.userDir(name)
	_ = os.MkdirAll(filepath.Join(home, "progress"), 0o700)

	legacyProgress := filepath.Join(s.cfg.DataDir, "progress")
	if entries, err := os.ReadDir(legacyProgress); err == nil && len(entries) > 0 {
		target := filepath.Join(home, "progress")
		if existing, err := os.ReadDir(target); err == nil && len(existing) == 0 {
			for _, e := range entries {
				if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
					continue
				}
				if blob, err := os.ReadFile(filepath.Join(legacyProgress, e.Name())); err == nil {
					_ = fsutil.WriteAtomic(filepath.Join(target, e.Name()), blob, 0o600)
				}
			}
		}
	}
	for _, fn := range []string{"collections.json", "pausemarks.json", "layout.json"} {
		src := filepath.Join(s.cfg.DataDir, fn)
		dst := filepath.Join(home, fn)
		if _, err := os.Stat(dst); err == nil {
			continue
		}
		if blob, err := os.ReadFile(src); err == nil {
			_ = fsutil.WriteAtomic(dst, blob, 0o600)
		}
	}
	_ = s.Reload()
}

// UserNames 返回全部用户名（已排序）。
func (s *Store) UserNames() []string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	names := make([]string, 0, len(s.users))
	for n := range s.users {
		names = append(names, n)
	}
	sort.Strings(names)
	return names
}

// UsersJSON 输出 {"users":[{user,role,created}]} 的数组部分。
func (s *Store) UsersJSON() []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()

	names := make([]string, 0, len(s.users))
	for n := range s.users {
		names = append(names, n)
	}
	sort.Strings(names)

	var buf bytes.Buffer
	buf.WriteByte('[')
	for i, n := range names {
		if i > 0 {
			buf.WriteByte(',')
		}
		u := s.users[n]
		fmt.Fprintf(&buf, `{"user":%s,"role":%s,"created":%d}`, jsonString(n), jsonString(u.acc.Role), u.acc.Created)
	}
	buf.WriteByte(']')
	return buf.Bytes()
}

// ---- 进度 ----

func loadProgress(u *userState, dir string) {
	names, err := fsutil.ReadDirNames(dir)
	if err != nil {
		return
	}
	for _, fn := range names {
		if !strings.HasSuffix(fn, ".json") {
			continue
		}
		id := strings.TrimSuffix(fn, ".json")
		if !fsutil.IsHex(id) {
			continue
		}
		blob, err := os.ReadFile(filepath.Join(dir, fn))
		if err != nil {
			continue
		}
		var rec Progress
		if err := json.Unmarshal(blob, &rec); err != nil {
			continue
		}
		if rec.Done == nil {
			rec.Done = []int{}
		}
		u.progress[id] = rec
	}
}

// ProgressItemsJSON 输出进度 items 对象；only 非空时只输出单本。
func (s *Store) ProgressItemsJSON(user, only string) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var buf bytes.Buffer
	buf.WriteByte('{')
	u := s.users[user]
	if u != nil {
		if only != "" {
			if rec, ok := u.progress[only]; ok {
				writeProgressKV(&buf, only, rec, false)
			}
		} else {
			keys := make([]string, 0, len(u.progress))
			for k := range u.progress {
				keys = append(keys, k)
			}
			sort.Strings(keys)
			for i, k := range keys {
				writeProgressKV(&buf, k, u.progress[k], i > 0)
			}
		}
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func writeProgressKV(buf *bytes.Buffer, key string, rec Progress, comma bool) {
	if comma {
		buf.WriteByte(',')
	}
	buf.WriteString(jsonString(key))
	buf.WriteByte(':')
	blob, err := json.Marshal(rec)
	if err != nil {
		buf.WriteString(`{"index":0,"time":0,"done":[],"updatedAt":0}`)
		return
	}
	buf.Write(blob)
}

// SetProgress 更新内存里的进度并打脏标记，由 flusher 落盘。
func (s *Store) SetProgress(user, bookHex string, rec Progress) {
	if rec.Done == nil {
		rec.Done = []int{}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[user]
	if u == nil {
		return
	}
	if u.progress == nil {
		u.progress = make(map[string]Progress)
	}
	u.progress[bookHex] = rec
	if u.dirtyProgress == nil {
		u.dirtyProgress = make(map[string]bool)
	}
	u.dirtyProgress[bookHex] = true
	u.revProgress++
	u.gen++
}

// ProgressRev 返回进度版本号（用于 ETag）。
func (s *Store) ProgressRev(user string) uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.users[user]; u != nil {
		return u.revProgress
	}
	return 0
}

// ---- 合集 / 暂停记录 / 布局 ----

func readRaw(path string) json.RawMessage {
	blob, err := os.ReadFile(path)
	if err != nil || len(bytes.TrimSpace(blob)) == 0 {
		return nil
	}
	if !json.Valid(blob) {
		return nil
	}
	return json.RawMessage(bytes.TrimSpace(blob))
}

// normalizePauseMarks 把 1.6.0 之前的裸数组包成 {"items":…,"removed":{}}。
func normalizePauseMarks(raw json.RawMessage) json.RawMessage {
	trimmed := bytes.TrimSpace(raw)
	if len(trimmed) == 0 {
		return nil
	}
	if trimmed[0] == '[' {
		var buf bytes.Buffer
		buf.WriteString(`{"items":`)
		buf.Write(trimmed)
		buf.WriteString(`,"removed":{}}`)
		return json.RawMessage(buf.Bytes())
	}
	return json.RawMessage(trimmed)
}

// CollectionsJSON 返回合集数组（没有文件时为空数组）。
func (s *Store) CollectionsJSON(user string) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.users[user]; u != nil && len(u.collections) > 0 {
		return []byte(u.collections)
	}
	return []byte("[]")
}

// SetCollections 整体覆盖合集列表。
func (s *Store) SetCollections(user string, raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[user]
	if u == nil {
		return
	}
	u.collections = json.RawMessage(bytes.TrimSpace(raw))
	u.dirtyCols = true
	u.revCols++
	u.gen++
	u.colsTag = tagOf(u.collections)
}

// PauseMarksJSON 返回 {"items":…,"removed":…}。
func (s *Store) PauseMarksJSON(user string) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.users[user]; u != nil && len(u.pausemarks) > 0 {
		return []byte(u.pausemarks)
	}
	return []byte(`{"items":[],"removed":{}}`)
}

// SetPauseMarks 整体覆盖暂停记录。
func (s *Store) SetPauseMarks(user string, raw json.RawMessage) {
	normalized := normalizePauseMarks(raw)
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[user]
	if u == nil {
		return
	}
	u.pausemarks = normalized
	u.dirtyPM = true
	u.revPM++
	u.gen++
}

// LayoutJSON 返回布局对象（没有文件时 columns=0）。
func (s *Store) LayoutJSON(user string) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.users[user]; u != nil && len(u.layout) > 0 {
		return []byte(u.layout)
	}
	return []byte(`{"columns":0}`)
}

// SetLayout 整体覆盖布局。
func (s *Store) SetLayout(user string, raw json.RawMessage) {
	s.mu.Lock()
	defer s.mu.Unlock()
	u := s.users[user]
	if u == nil {
		return
	}
	u.layout = json.RawMessage(bytes.TrimSpace(raw))
	u.dirtyLayout = true
	u.revLayout++
	u.gen++
}

// UserTags 返回该用户合集/暂停记录/布局的版本号，供 sync 与 ETag 使用。
func (s *Store) UserTags(user string) (cols string, revPM, revLayout uint64) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	if u := s.users[user]; u != nil {
		return u.colsTag, u.revPM, u.revLayout
	}
	return "none", 0, 0
}

// ---- 元数据 ----

type metaPayload struct {
	ID        string `json:"id"`
	Title     string `json:"title"`
	Desc      string `json:"desc"`
	Palette   *int   `json:"palette"`
	Cover     string `json:"cover"`
	CoverType string `json:"coverType"`
	UpdatedAt int64  `json:"updatedAt"`
}

func parseMetaItem(id string, raw json.RawMessage) *MetaItem {
	item := &MetaItem{ID: id, Raw: raw}
	var p metaPayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return item
	}
	item.Title = p.Title
	item.Desc = p.Desc
	item.Palette = p.Palette
	item.UpdatedAt = p.UpdatedAt
	item.CoverType = p.CoverType
	item.HasCover = strings.TrimSpace(p.Cover) != ""
	return item
}

func coverExt(coverType string) string {
	switch strings.ToLower(strings.TrimSpace(coverType)) {
	case "image/jpeg", "image/jpg":
		return "jpg"
	case "image/png":
		return "png"
	case "image/webp":
		return "webp"
	case "image/gif":
		return "gif"
	default:
		return "bin"
	}
}

// ensureCoverFile 把 base64 封面落成独立文件（只做一次），返回是否成功。
func (s *Store) ensureCoverFile(item *MetaItem) {
	if !item.HasCover {
		return
	}
	var p metaPayload
	if err := json.Unmarshal(item.Raw, &p); err != nil {
		return
	}
	if strings.TrimSpace(p.Cover) == "" {
		item.HasCover = false
		return
	}
	ext := coverExt(p.CoverType)
	path := filepath.Join(s.cfg.CoversDir, item.ID+"."+ext)
	if info, err := os.Stat(path); err == nil && info.Size() > 0 {
		item.CoverPath = path
		return
	}
	blob, err := base64.StdEncoding.DecodeString(strings.TrimSpace(p.Cover))
	if err != nil || len(blob) == 0 {
		item.HasCover = false
		return
	}
	if err := fsutil.WriteAtomic(path, blob, 0o644); err != nil {
		item.HasCover = false
		return
	}
	item.CoverPath = path
}

// SetMeta 写入一本书的元数据（立即落盘，管理员操作不常见）。
func (s *Store) SetMeta(id string, raw json.RawMessage) error {
	if !fsutil.IsHex(id) || len(id) > 400 {
		return errors.New("bad id")
	}
	item := parseMetaItem(id, raw)

	// 封面有变化就重写封面文件；封面被清空就删掉旧文件
	ext := coverExt(item.CoverType)
	newPath := filepath.Join(s.cfg.CoversDir, id+"."+ext)
	s.mu.RLock()
	old, hadOld := s.meta[id]
	s.mu.RUnlock()
	if hadOld && old.CoverPath != "" && old.CoverPath != newPath {
		_ = os.Remove(old.CoverPath)
	}

	var p metaPayload
	if err := json.Unmarshal(raw, &p); err == nil && strings.TrimSpace(p.Cover) != "" {
		if blob, derr := base64.StdEncoding.DecodeString(strings.TrimSpace(p.Cover)); derr == nil && len(blob) > 0 {
			if werr := fsutil.WriteAtomic(newPath, blob, 0o644); werr == nil {
				item.CoverPath = newPath
			} else {
				item.HasCover = false
			}
		} else {
			item.HasCover = false
		}
	} else {
		item.HasCover = false
		if hadOld && old.CoverPath != "" {
			_ = os.Remove(old.CoverPath)
		}
		item.CoverPath = ""
	}

	if err := fsutil.WriteAtomic(filepath.Join(s.cfg.MetaDir, id+".json"), raw, 0o644); err != nil {
		return err
	}

	s.mu.Lock()
	s.meta[id] = item
	s.metaRev++
	s.metaTag = metaTag(s.meta)
	s.mu.Unlock()
	return nil
}

// ---- v2 写入：只改部分字段，封面不用跟着重传 ----

// MetaFields 是 v2 写入允许修改的文本字段。
type MetaFields struct {
	Title     string
	Desc      string
	Palette   *int
	UpdatedAt int64
}

func marshalField(v any) json.RawMessage {
	blob, err := json.Marshal(v)
	if err != nil {
		return json.RawMessage("null")
	}
	return blob
}

// patchMeta 在保留原有字段（包括 base64 封面）的前提下改写若干字段，
// 这样旧客户端读到的 JSON 结构不变，新客户端也不用重传封面。
func (s *Store) patchMeta(id string, mutate func(map[string]json.RawMessage)) error {
	if !fsutil.IsHex(id) || len(id) > 400 {
		return errors.New("bad id")
	}

	s.mu.RLock()
	var raw json.RawMessage
	if item, ok := s.meta[id]; ok {
		raw = item.Raw
	}
	s.mu.RUnlock()

	fields := map[string]json.RawMessage{}
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &fields); err != nil {
			// 旧文件坏掉就当没有，按新字段重建
			fields = map[string]json.RawMessage{}
		}
	}
	mutate(fields)

	blob, err := json.Marshal(fields)
	if err != nil {
		return err
	}
	return s.SetMeta(id, blob)
}

// UpdateMetaFields 只改书名 / 简介 / 配色 / 时间；封面保持不变（clearCover 为 true 时清空）。
func (s *Store) UpdateMetaFields(id string, f MetaFields, clearCover bool) error {
	return s.patchMeta(id, func(m map[string]json.RawMessage) {
		m["id"] = marshalField(id)
		m["title"] = marshalField(f.Title)
		m["desc"] = marshalField(f.Desc)
		m["palette"] = marshalField(f.Palette)
		m["updatedAt"] = marshalField(f.UpdatedAt)
		if clearCover {
			delete(m, "cover")
			delete(m, "coverType")
		}
	})
}

// SetCover 替换封面：写封面文件，同时把 base64 同步进旧格式 JSON，老客户端继续能用。
func (s *Store) SetCover(id string, blob []byte, coverType string, updatedAt int64) error {
	if len(blob) == 0 {
		return errors.New("empty cover")
	}
	return s.patchMeta(id, func(m map[string]json.RawMessage) {
		m["id"] = marshalField(id)
		m["cover"] = marshalField(base64.StdEncoding.EncodeToString(blob))
		m["coverType"] = marshalField(coverType)
		m["updatedAt"] = marshalField(updatedAt)
	})
}

// ClearCover 删除封面。
func (s *Store) ClearCover(id string, updatedAt int64) error {
	return s.patchMeta(id, func(m map[string]json.RawMessage) {
		m["id"] = marshalField(id)
		delete(m, "cover")
		delete(m, "coverType")
		m["updatedAt"] = marshalField(updatedAt)
	})
}

// MetaItemsJSON 输出元数据 items 对象；v2 时不含封面字节。
func (s *Store) MetaItemsJSON(only string, v2 bool) []byte {
	s.mu.RLock()
	defer s.mu.RUnlock()

	var buf bytes.Buffer
	buf.WriteByte('{')
	if only != "" {
		if item, ok := s.meta[only]; ok {
			writeMetaKV(&buf, item, v2, false)
		}
	} else {
		keys := make([]string, 0, len(s.meta))
		for k := range s.meta {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for i, k := range keys {
			writeMetaKV(&buf, s.meta[k], v2, i > 0)
		}
	}
	buf.WriteByte('}')
	return buf.Bytes()
}

func writeMetaKV(buf *bytes.Buffer, item *MetaItem, v2, comma bool) {
	if comma {
		buf.WriteByte(',')
	}
	buf.WriteString(jsonString(item.ID))
	buf.WriteByte(':')
	if !v2 {
		buf.Write(item.Raw)
		return
	}
	view := MetaV2{
		Title:     item.Title,
		Desc:      item.Desc,
		Palette:   item.Palette,
		CoverType: item.CoverType,
		UpdatedAt: item.UpdatedAt,
	}
	if item.HasCover && item.CoverPath != "" {
		view.CoverURL = "/covers/" + item.ID + "?v=" + strconv.FormatInt(item.UpdatedAt, 10)
	}
	blob, err := json.Marshal(view)
	if err != nil {
		buf.WriteString("{}")
		return
	}
	buf.Write(blob)
}

// CoverPath 返回封面文件路径。
func (s *Store) CoverPath(id string) (string, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	item, ok := s.meta[id]
	if !ok || item.CoverPath == "" {
		return "", false
	}
	return item.CoverPath, true
}

// MetaRev 返回元数据版本号。
func (s *Store) MetaRev() uint64 {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.metaRev
}

// MetaTag 返回元数据内容指纹（只在内容变化时重算）。
func (s *Store) MetaTag() string {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.metaTag
}

// ---- 版本指纹与落盘 ----

func tagOf(raw json.RawMessage) string {
	if len(raw) == 0 {
		return "none"
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:8])
}

func metaTag(items map[string]*MetaItem) string {
	if len(items) == 0 {
		return "none"
	}
	keys := make([]string, 0, len(items))
	for k := range items {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		h.Write([]byte(k))
		h.Write(items[k].Raw)
	}
	return hex.EncodeToString(h.Sum(nil)[:8])
}

func jsonString(s string) string {
	blob, err := json.Marshal(s)
	if err != nil {
		return `""`
	}
	return string(blob)
}

type flushTask struct {
	user                           string
	gen                            uint64
	progress                       map[string]Progress
	cols                           json.RawMessage
	pm                             json.RawMessage
	layout                         json.RawMessage
	writeCol, writePM, writeLayout bool
}

// Flush 把脏数据写回磁盘。返回写出的文件数。
func (s *Store) Flush() int {
	s.flushMu.Lock()
	defer s.flushMu.Unlock()

	s.mu.Lock()
	var tasks []flushTask
	for name, u := range s.users {
		if len(u.dirtyProgress) == 0 && !u.dirtyCols && !u.dirtyPM && !u.dirtyLayout {
			continue
		}
		t := flushTask{user: name, gen: u.gen, writeCol: u.dirtyCols, writePM: u.dirtyPM, writeLayout: u.dirtyLayout}
		if len(u.dirtyProgress) > 0 {
			t.progress = make(map[string]Progress, len(u.dirtyProgress))
			for k := range u.dirtyProgress {
				t.progress[k] = u.progress[k]
			}
		}
		if u.dirtyCols {
			t.cols = u.collections
		}
		if u.dirtyPM {
			t.pm = u.pausemarks
		}
		if u.dirtyLayout {
			t.layout = u.layout
		}
		tasks = append(tasks, t)
	}
	s.mu.Unlock()

	written := 0
	for _, t := range tasks {
		home := s.userDir(t.user)
		if len(t.progress) > 0 {
			dir := filepath.Join(home, "progress")
			_ = os.MkdirAll(dir, 0o700)
			for id, rec := range t.progress {
				blob, err := json.Marshal(rec)
				if err != nil {
					continue
				}
				if err := fsutil.WriteAtomic(filepath.Join(dir, id+".json"), blob, 0o600); err == nil {
					written++
				}
			}
		}
		if t.writeCol && len(t.cols) > 0 {
			if fsutil.WriteAtomic(filepath.Join(home, "collections.json"), t.cols, 0o600) == nil {
				written++
			}
		}
		if t.writePM && len(t.pm) > 0 {
			if fsutil.WriteAtomic(filepath.Join(home, "pausemarks.json"), t.pm, 0o600) == nil {
				written++
			}
		}
		if t.writeLayout && len(t.layout) > 0 {
			if fsutil.WriteAtomic(filepath.Join(home, "layout.json"), t.layout, 0o600) == nil {
				written++
			}
		}

		// 只有这期间没人再改过，才清掉脏标记；否则下一轮重写
		s.mu.Lock()
		if u, ok := s.users[t.user]; ok && u.gen == t.gen {
			for id := range t.progress {
				delete(u.dirtyProgress, id)
			}
			if t.writeCol {
				u.dirtyCols = false
			}
			if t.writePM {
				u.dirtyPM = false
			}
			if t.writeLayout {
				u.dirtyLayout = false
			}
		}
		s.mu.Unlock()
	}
	return written
}

// StartFlusher 周期性落盘，ctx 结束时再刷一次。
func (s *Store) StartFlusher(ctx <-chan struct{}) {
	interval := s.cfg.FlushInterval
	if interval <= 0 {
		interval = 30 * time.Second
	}
	go func() {
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx:
				s.Flush()
				return
			case <-t.C:
				s.Flush()
				s.sessions.Sweep()
			}
		}
	}()
}

// HasPendingWrites 是否还有未落盘的改动（测试用）。
func (s *Store) HasPendingWrites() bool {
	s.mu.RLock()
	defer s.mu.RUnlock()
	for _, u := range s.users {
		if len(u.dirtyProgress) > 0 || u.dirtyCols || u.dirtyPM || u.dirtyLayout {
			return true
		}
	}
	return false
}
