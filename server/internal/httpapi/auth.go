package httpapi

import (
	"fmt"
	"net"
	"net/http"
	"strings"
	"time"

	"github.com/LyricsGod/luci-app-tingshu/server/internal/auth"
	"github.com/LyricsGod/luci-app-tingshu/server/internal/store"
)

// authInfo 是通过鉴权后的身份信息。
type authInfo struct {
	user  string
	role  string
	token string
}

func (s *Server) tokenFromRequest(r *http.Request) string {
	if t := strings.TrimSpace(r.Header.Get("X-Auth-Token")); t != "" {
		return t
	}
	if a := strings.TrimSpace(r.Header.Get("Authorization")); a != "" {
		if len(a) > 7 && strings.EqualFold(a[:7], "Bearer ") {
			return strings.TrimSpace(a[7:])
		}
	}
	if c, err := r.Cookie("tingshu_session"); err == nil {
		return c.Value
	}
	return ""
}

// sessionInfo 只看真实会话（旧 CGI 的 auth status 就是这个语义，
// 不受 TINGSHU_AUTH_DISABLED 影响）。
func (s *Server) sessionInfo(r *http.Request) (authInfo, bool) {
	token := s.tokenFromRequest(r)
	sess, ok := s.store.Sessions().Get(token)
	if !ok {
		return authInfo{}, false
	}
	// 角色以账号文件为准，避免会话里残留旧角色
	role := s.store.Role(sess.User)
	if role == "" {
		return authInfo{}, false
	}
	return authInfo{user: sess.User, role: role, token: token}, true
}

// authenticate 解析会话；成功返回身份。
// 关闭鉴权（仅测试）时直接当管理员，与旧 ts_require_auth 行为一致。
func (s *Server) authenticate(r *http.Request) (authInfo, bool) {
	if s.cfg.AuthDisabled {
		return authInfo{user: "admin", role: "admin"}, true
	}
	return s.sessionInfo(r)
}

func (s *Server) requireAuth(w http.ResponseWriter, r *http.Request) (authInfo, bool) {
	info, ok := s.authenticate(r)
	if !ok {
		s.fail(w, r, http.StatusUnauthorized, "unauthorized")
		return authInfo{}, false
	}
	return info, true
}

func (s *Server) requireAdmin(w http.ResponseWriter, r *http.Request) (authInfo, bool) {
	info, ok := s.requireAuth(w, r)
	if !ok {
		return authInfo{}, false
	}
	if info.role != "admin" {
		s.fail(w, r, http.StatusForbidden, "forbidden")
		return authInfo{}, false
	}
	return info, true
}

func (s *Server) setSessionCookie(w http.ResponseWriter, token string) {
	http.SetCookie(w, &http.Cookie{
		Name:     "tingshu_session",
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   int(s.cfg.SessionTTL.Seconds()),
	})
}

func (s *Server) clearSessionCookie(w http.ResponseWriter) {
	http.SetCookie(w, &http.Cookie{
		Name:     "tingshu_session",
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		MaxAge:   0,
	})
}

// ---- 登录限速（替代旧实现里的 sleep 1） ----

const (
	loginWindow  = time.Minute
	loginMaxFail = 5
)

func (s *Server) allowLogin(key string) bool {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	now := time.Now()

	// 表大了就顺手清掉过期窗口，避免长期运行后无限增长
	if len(s.loginFails) > 256 {
		for k, v := range s.loginFails {
			if now.After(v.until) {
				delete(s.loginFails, k)
			}
		}
	}

	fw := s.loginFails[key]
	if fw == nil || now.After(fw.until) {
		s.loginFails[key] = &failWindow{count: 0, until: now.Add(loginWindow)}
		return true
	}
	return fw.count < loginMaxFail
}

func (s *Server) recordLoginFailure(key string) {
	s.loginMu.Lock()
	defer s.loginMu.Unlock()
	fw := s.loginFails[key]
	if fw == nil || time.Now().After(fw.until) {
		s.loginFails[key] = &failWindow{count: 1, until: time.Now().Add(loginWindow)}
		return
	}
	fw.count++
}

func (s *Server) clearLoginFailures(key string) {
	s.loginMu.Lock()
	delete(s.loginFails, key)
	s.loginMu.Unlock()
}

func clientKey(r *http.Request, user string) string {
	host := r.RemoteAddr
	if h, _, err := net.SplitHostPort(r.RemoteAddr); err == nil {
		host = h
	}
	return user + "|" + host
}

// ---- /cgi-ts/auth ----

func (s *Server) handleAuth(w http.ResponseWriter, r *http.Request) {
	action := r.URL.Query().Get("action")
	if action == "" {
		action = "status"
	}

	switch action {
	case "status":
		info, authed := s.sessionInfo(r)
		body := fmt.Sprintf(`{"ok":true,"configured":%t,"authenticated":%t,"user":%s,"role":%s}`,
			s.store.UserCount() > 0, authed, jsonQuote(info.user), jsonQuote(info.role))
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: []byte(body), cache: "no-store"})

	case "setup":
		if !isPost(r) {
			s.fail(w, r, http.StatusBadRequest, "post required")
			return
		}
		body, err := readBody(r, 16384)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		if s.store.UserCount() > 0 {
			s.fail(w, r, http.StatusForbidden, "already configured")
			return
		}
		u := formValue(body, "u")
		p := formValue(body, "p")
		if !auth.ValidUserName(u) {
			s.fail(w, r, http.StatusBadRequest, "用户名只能包含字母、数字、下划线和横线（1-32 位）")
			return
		}
		if err := s.store.CreateUser(u, p, "admin"); err != nil {
			switch err {
			case store.ErrBadPassword:
				s.fail(w, r, http.StatusBadRequest, "密码至少 6 位")
			case store.ErrUserExists:
				s.fail(w, r, http.StatusBadRequest, "用户名已存在")
			default:
				s.fail(w, r, http.StatusInternalServerError, "创建失败，请检查磁盘空间")
			}
			return
		}
		s.store.MigrateLegacy(u)

		token, err := s.store.Sessions().Create(u, "admin")
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "创建会话失败")
			return
		}
		s.setSessionCookie(w, token)
		s.send(w, r, reply{
			status: http.StatusOK, ctype: jsonCType, cache: "no-store",
			body: []byte(fmt.Sprintf(`{"ok":true,"user":%s,"role":"admin","token":%s}`, jsonQuote(u), jsonQuote(token))),
		})

	case "login":
		if !isPost(r) {
			s.fail(w, r, http.StatusBadRequest, "post required")
			return
		}
		body, err := readBody(r, 16384)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		u := formValue(body, "u")
		p := formValue(body, "p")
		key := clientKey(r, u)
		if !s.allowLogin(key) {
			s.fail(w, r, http.StatusTooManyRequests, "登录尝试过于频繁，请稍后再试")
			return
		}
		if !s.store.CheckPassword(u, p) {
			s.recordLoginFailure(key)
			s.fail(w, r, http.StatusUnauthorized, "用户名或密码不对")
			return
		}
		s.clearLoginFailures(key)

		role := s.store.Role(u)
		token, err := s.store.Sessions().Create(u, role)
		if err != nil {
			s.fail(w, r, http.StatusInternalServerError, "创建会话失败")
			return
		}
		s.setSessionCookie(w, token)
		s.send(w, r, reply{
			status: http.StatusOK, ctype: jsonCType, cache: "no-store",
			body: []byte(fmt.Sprintf(`{"ok":true,"user":%s,"role":%s,"token":%s}`,
				jsonQuote(u), jsonQuote(role), jsonQuote(token))),
		})

	case "logout":
		token := s.tokenFromRequest(r)
		if auth.IsToken(token) {
			s.store.Sessions().Delete(token)
		}
		s.clearSessionCookie(w)
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})

	case "password":
		if !isPost(r) {
			s.fail(w, r, http.StatusBadRequest, "post required")
			return
		}
		info, ok := s.requireAuth(w, r)
		if !ok {
			return
		}
		body, err := readBody(r, 16384)
		if err != nil {
			s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
			return
		}
		old := formValue(body, "old")
		next := formValue(body, "p")
		if !s.store.CheckPassword(info.user, old) {
			s.fail(w, r, http.StatusBadRequest, "原密码不对")
			return
		}
		// 自己改密码不踢当前会话
		if err := s.store.SetPassword(info.user, next, false); err != nil {
			switch err {
			case store.ErrBadPassword:
				s.fail(w, r, http.StatusBadRequest, "新密码至少 6 位")
			default:
				s.fail(w, r, http.StatusInternalServerError, "保存失败")
			}
			return
		}
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})

	default:
		s.fail(w, r, http.StatusBadRequest, "unknown action")
	}
}

// ---- /cgi-ts/users ----

func (s *Server) handleUsers(w http.ResponseWriter, r *http.Request) {
	info, ok := s.requireAdmin(w, r)
	if !ok {
		return
	}

	if r.Method == http.MethodGet {
		body := []byte(`{"ok":true,"users":`)
		body = append(body, s.store.UsersJSON()...)
		body = append(body, '}')
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: body, cache: "no-store"})
		return
	}
	if !isPost(r) {
		s.fail(w, r, http.StatusBadRequest, "post required")
		return
	}

	body, err := readBody(r, 16384)
	if err != nil {
		s.fail(w, r, http.StatusRequestEntityTooLarge, "too large")
		return
	}
	action := r.URL.Query().Get("action")

	// 串行化，防止两个管理员同时建同名用户（旧实现用 flock）
	s.usersMu.Lock()
	defer s.usersMu.Unlock()

	switch action {
	case "create":
		u := formValue(body, "u")
		p := formValue(body, "p")
		role := formValue(body, "role")
		if role == "" {
			role = "user"
		}
		if err := s.store.CreateUser(u, p, role); err != nil {
			switch err {
			case store.ErrNameInvalid:
				s.fail(w, r, http.StatusBadRequest, "用户名只能包含字母、数字、下划线和横线（1-32 位）")
			case store.ErrUserExists:
				s.fail(w, r, http.StatusBadRequest, "用户名已存在")
			case store.ErrBadPassword:
				s.fail(w, r, http.StatusBadRequest, "密码至少 6 位")
			case store.ErrBadRole:
				s.fail(w, r, http.StatusBadRequest, "角色只能是 admin 或 user")
			default:
				s.fail(w, r, http.StatusInternalServerError, "创建失败")
			}
			return
		}
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})

	case "reset":
		u := formValue(body, "u")
		p := formValue(body, "p")
		if !s.store.UserExists(u) {
			s.fail(w, r, http.StatusNotFound, "用户不存在")
			return
		}
		if err := s.store.SetPassword(u, p, true); err != nil {
			switch err {
			case store.ErrBadPassword:
				s.fail(w, r, http.StatusBadRequest, "密码至少 6 位")
			default:
				s.fail(w, r, http.StatusInternalServerError, "保存失败")
			}
			return
		}
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})

	case "delete":
		u := formValue(body, "u")
		if !s.store.UserExists(u) {
			s.fail(w, r, http.StatusNotFound, "用户不存在")
			return
		}
		if u == info.user {
			s.fail(w, r, http.StatusBadRequest, "不能删除当前登录的账号")
			return
		}
		if s.store.Role(u) == "admin" && s.store.AdminCount() <= 1 {
			s.fail(w, r, http.StatusBadRequest, "至少保留一个管理员")
			return
		}
		if err := s.store.DeleteUser(u); err != nil {
			s.fail(w, r, http.StatusInternalServerError, "删除失败")
			return
		}
		s.send(w, r, reply{status: http.StatusOK, ctype: jsonCType, body: okBody(""), cache: "no-store"})

	default:
		s.fail(w, r, http.StatusBadRequest, "unknown action")
	}
}
