package auth

import (
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 由 `openssl passwd -6 -salt <salt> <pw>` 生成的参考向量。
var cryptVectors = []struct {
	salt, password, want string
}{
	{
		"0123456789abcdef", "hunter2",
		"$6$0123456789abcdef$GrCa1cuN5Plxg4bUmR0cJ9ohuWHAeWGcvZKD2crRyMGZbkg3t90kKEdI82BGc7AiTt5KY9TA0pFYP2h0miibi1",
	},
	{
		"abc", "x",
		"$6$abc$K4v3HcZ8yAmpRfxML6S46NCcqy9r4/KdbQpFvqSWsBf4dgySOEOo1DHJTrmn2BsJK2aNmPN8Tfb826D2o9.z51",
	},
}

func TestCryptSHA512MatchesOpenSSL(t *testing.T) {
	for _, v := range cryptVectors {
		if got := CryptSHA512(v.password, v.salt, DefaultRounds); got != v.want {
			t.Errorf("CryptSHA512(%q,%q) =\n %s\nwant\n %s", v.password, v.salt, got, v.want)
		}
	}
}

// 机器上装了 openssl 就再对一遍随机输入，防止只对上了固定向量。
func TestCryptSHA512AgainstOpenSSLBinary(t *testing.T) {
	bin, err := exec.LookPath("openssl")
	if err != nil {
		t.Skip("没有 openssl，跳过交叉验证")
	}
	cases := []struct{ salt, pw string }{
		{"sAlT1234", "p@ssw0rd"},
		{"0123456789abcdefgh", "超过十六位的盐"}, // salt 会被截断到 16
		{"a", strings.Repeat("长", 40)},
	}
	for _, c := range cases {
		out, err := exec.Command(bin, "passwd", "-6", "-salt", c.salt, c.pw).Output()
		if err != nil {
			t.Fatalf("openssl 失败: %v", err)
		}
		want := strings.TrimSpace(string(out))
		if got := CryptSHA512(c.pw, c.salt, DefaultRounds); got != want {
			t.Errorf("salt=%q pw=%q\n got %s\nwant %s", c.salt, c.pw, got, want)
		}
	}
}

func TestVerifyPassword(t *testing.T) {
	stored := CryptSHA512("hunter2", "0123456789abcdef", DefaultRounds)
	if !VerifyPassword(stored, "hunter2") {
		t.Fatal("正确密码应该通过")
	}
	if VerifyPassword(stored, "wrong") {
		t.Fatal("错误密码不应该通过")
	}
	if VerifyPassword("plain", "hunter2") {
		t.Fatal("非 $6$ 格式不应该通过")
	}
	if VerifyPassword("$6$nosalt", "hunter2") {
		t.Fatal("残缺哈希不应该通过")
	}

	// rounds 段也要能解析
	withRounds := CryptSHA512("pw123456", "abcd", 1000)
	if !strings.Contains(withRounds, "rounds=1000") {
		t.Fatalf("非默认 rounds 应该写进前缀: %s", withRounds)
	}
	if !VerifyPassword(withRounds, "pw123456") {
		t.Fatal("rounds 哈希应该能校验")
	}
}

func TestSaltAndTokenShape(t *testing.T) {
	salt, err := NewSalt()
	if err != nil {
		t.Fatal(err)
	}
	if len(salt) != 16 {
		t.Fatalf("salt 长度应为 16，实际 %d", len(salt))
	}

	s := NewSessions("", time.Hour)
	token, err := s.Create("admin", "admin")
	if err != nil {
		t.Fatal(err)
	}
	if !IsToken(token) {
		t.Fatalf("token 形态不对: %s", token)
	}
	sess, ok := s.Get(token)
	if !ok || sess.User != "admin" || sess.Role != "admin" {
		t.Fatalf("会话读取不对: %+v ok=%v", sess, ok)
	}
	s.Delete(token)
	if _, ok := s.Get(token); ok {
		t.Fatal("删除后不应该读到会话")
	}
	if _, ok := s.Get("not-a-token"); ok {
		t.Fatal("非法 token 不应该通过")
	}
}

func TestExpiredSession(t *testing.T) {
	s := NewSessions("", time.Hour)
	s.items["aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"] = Session{
		User: "u", Role: "user", Expires: time.Now().Add(-time.Minute).Unix(),
	}
	if _, ok := s.Get("aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"); ok {
		t.Fatal("过期会话不应该通过")
	}
}

func TestValidators(t *testing.T) {
	for _, ok := range []string{"admin", "a_b-c", "A1", strings.Repeat("a", 32)} {
		if !ValidUserName(ok) {
			t.Errorf("应该合法: %q", ok)
		}
	}
	for _, bad := range []string{"", "a b", "a/b", "..", strings.Repeat("a", 33), "中文"} {
		if ValidUserName(bad) {
			t.Errorf("应该非法: %q", bad)
		}
	}
	if !ValidRole("admin") || !ValidRole("user") || ValidRole("root") {
		t.Error("角色校验不对")
	}
	if !ValidPassword("123456") || ValidPassword("12345") || ValidPassword("12345\n") {
		t.Error("密码校验不对")
	}
}
