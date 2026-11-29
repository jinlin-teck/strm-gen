package auth

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestHashAndVerifyPassword(t *testing.T) {
	if _, err := HashPassword("12345"); err == nil {
		t.Fatal("短于最小长度的密码应被拒绝")
	}
	if _, err := HashPassword(strings.Repeat("a", MaxPasswordLen+1)); err == nil {
		t.Fatal("超长密码应被拒绝")
	}

	h1, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatalf("HashPassword 失败: %v", err)
	}
	h2, err := HashPassword("correct-horse-battery")
	if err != nil {
		t.Fatalf("HashPassword 失败: %v", err)
	}
	if h1 == h2 {
		t.Fatal("两次哈希同一密码应使用不同随机盐")
	}
	if !IsValidHash(h1) {
		t.Fatalf("IsValidHash 应认可合法哈希: %s", h1)
	}
	if !VerifyPassword("correct-horse-battery", h1) {
		t.Fatal("正确密码应校验通过")
	}
	if VerifyPassword("wrong-password", h1) {
		t.Fatal("错误密码不应校验通过")
	}

	for _, bad := range []string{
		"",
		"plain-text",
		"pbkdf2$sha1$210000$AAAA$BBBB",
		"pbkdf2$sha256$100$AAAA$BBBB",
		"pbkdf2$sha256$210000$!bad!$BBBB",
	} {
		if IsValidHash(bad) || VerifyPassword("correct-horse-battery", bad) {
			t.Fatalf("非法哈希不应被接受: %q", bad)
		}
	}
}

func TestGenerateAPIKey(t *testing.T) {
	k1, err := GenerateAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	k2, err := GenerateAPIKey()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(k1, "sgk_") || len(k1) < 40 {
		t.Fatalf("API Key 格式异常: %q", k1)
	}
	if k1 == k2 {
		t.Fatal("生成的 API Key 不应重复")
	}
}

func TestSessionManagerLifecycle(t *testing.T) {
	now := time.Unix(1700000000, 0)
	sm := NewSessionManager()
	sm.now = func() time.Time { return now }

	tok, err := sm.Create("admin", time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	if user, ok := sm.Validate(tok); !ok || user != "admin" {
		t.Fatalf("有效会话校验失败: user=%q ok=%v", user, ok)
	}

	// 过期后失效
	now = now.Add(61 * time.Minute)
	if _, ok := sm.Validate(tok); ok {
		t.Fatal("过期会话不应继续有效")
	}

	// 删除与全量吊销
	tok1, _ := sm.Create("admin", time.Hour)
	tok2, _ := sm.Create("admin", time.Hour)
	sm.Delete(tok1)
	if _, ok := sm.Validate(tok1); ok {
		t.Fatal("已删除会话不应有效")
	}
	if _, ok := sm.Validate(tok2); !ok {
		t.Fatal("未删除会话应仍有效")
	}
	sm.RevokeAll()
	if _, ok := sm.Validate(tok2); ok {
		t.Fatal("RevokeAll 后所有会话应失效")
	}

	// 超出容量上限时淘汰最早到期项，不报错也不泄漏
	for i := 0; i < maxSessions+10; i++ {
		if _, err := sm.Create(fmt.Sprintf("u-%d", i), time.Duration(i+1)*time.Minute); err != nil {
			t.Fatal(err)
		}
	}
	if len(sm.sessions) > maxSessions {
		t.Fatalf("会话数超限: %d > %d", len(sm.sessions), maxSessions)
	}
}

func TestLoginLimiter(t *testing.T) {
	now := time.Unix(1700000000, 0)
	lim := NewLoginLimiter()
	lim.now = func() time.Time { return now }

	ip := "192.168.1.100"
	for i := 0; i < defaultMaxFails; i++ {
		if ok, _ := lim.Allow(ip); !ok {
			t.Fatalf("第 %d 次失败前不应限流", i+1)
		}
		lim.RecordFailure(ip)
	}
	if ok, wait := lim.Allow(ip); ok || wait <= 0 {
		t.Fatalf("达到失败阈值后应触发限流: ok=%v wait=%v", ok, wait)
	}
	// 其他 IP 不受影响
	if ok, _ := lim.Allow("192.168.1.101"); !ok {
		t.Fatal("其他 IP 不应受影响")
	}

	// 登录成功清零
	lim.Reset(ip)
	if ok, _ := lim.Allow(ip); !ok {
		t.Fatal("Reset 后应允许继续尝试")
	}

	// 窗口滑过后自动恢复
	for i := 0; i < defaultMaxFails; i++ {
		lim.RecordFailure(ip)
	}
	now = now.Add(defaultWindow + time.Second)
	if ok, _ := lim.Allow(ip); !ok {
		t.Fatal("窗口过期后应恢复允许")
	}

	// TryBegin / End 并发占位：在途达到上限时阻止额外请求
	lim2 := NewLoginLimiter()
	lim2.now = func() time.Time { return now }
	for i := 0; i < defaultMaxFails; i++ {
		if ok, _ := lim2.TryBegin("10.0.0.1"); !ok {
			t.Fatalf("第 %d 个在途槽应被允许", i+1)
		}
	}
	if ok, _ := lim2.TryBegin("10.0.0.1"); ok {
		t.Fatal("在途计数达到阈值后应拦截并发请求")
	}
	lim2.End("10.0.0.1", LoginSucceeded)
	if ok, _ := lim2.TryBegin("10.0.0.1"); !ok {
		t.Fatal("成功结束重置后应允许再次尝试")
	}

	lim2.RecordFailure(ip)
	if ok, _ := lim2.TryBegin(ip); !ok {
		t.Fatal("应允许已有一次失败的 IP 再次尝试")
	}
	lim2.End(ip, LoginCanceled)
	if len(lim2.failures[ip]) != 1 || lim2.inflight[ip] != 0 {
		t.Fatal("取消登录应只释放在途占位并保留失败计数")
	}

	// 满表淘汰仅移除最旧 IP，不得解封活跃封禁 IP
	lim3 := NewLoginLimiter()
	lim3.now = func() time.Time { return now }
	lim3.RecordFailure("oldest-ip")
	now = now.Add(time.Second)
	for i := 0; i < defaultMaxFails; i++ {
		lim3.RecordFailure("banned-ip")
	}
	for i := 0; i < defaultMaxIPs; i++ {
		lim3.RecordFailure(fmt.Sprintf("10.1.%d.%d", i/250, i%250))
	}
	if ok, _ := lim3.Allow("banned-ip"); ok {
		t.Fatal("满表淘汰不应误解封活跃高危 IP")
	}
}
