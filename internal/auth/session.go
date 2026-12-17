package auth

import (
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"fmt"
	"sync"
	"time"
)

const (
	maxSessions     = 256
	defaultMaxIPs   = 4096
	defaultMaxFails = 10
	defaultWindow   = 5 * time.Minute
)

type sessionEntry struct {
	username  string
	expiresAt time.Time
}

// SessionManager 管理内存态登录会话，内存仅保存令牌的 SHA-256 摘要。
type SessionManager struct {
	mu       sync.Mutex
	sessions map[[32]byte]sessionEntry
	now      func() time.Time
}

// NewSessionManager 创建会话管理器。
func NewSessionManager() *SessionManager {
	return &SessionManager{
		sessions: make(map[[32]byte]sessionEntry),
		now:      time.Now,
	}
}

// Create 生成新会话令牌并记录到期时间。
func (m *SessionManager) Create(username string, ttl time.Duration) (string, error) {
	if ttl <= 0 {
		ttl = 24 * time.Hour
	}
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		return "", fmt.Errorf("生成会话令牌失败: %w", err)
	}
	token := base64.RawURLEncoding.EncodeToString(raw)
	sum := sha256.Sum256([]byte(token))

	m.mu.Lock()
	defer m.mu.Unlock()
	now := m.now()
	m.pruneLocked(now)
	// 容量达到上限时淘汰最早到期的会话，防止恶意创建导致内存膨胀。
	for len(m.sessions) >= maxSessions {
		var oldestKey [32]byte
		var oldestExp time.Time
		first := true
		for k, v := range m.sessions {
			if first || v.expiresAt.Before(oldestExp) {
				oldestKey = k
				oldestExp = v.expiresAt
				first = false
			}
		}
		if first {
			break
		}
		delete(m.sessions, oldestKey)
	}
	m.sessions[sum] = sessionEntry{
		username:  username,
		expiresAt: now.Add(ttl),
	}
	return token, nil
}

// Validate 校验令牌是否有效，返回对应用户名。
func (m *SessionManager) Validate(token string) (string, bool) {
	if token == "" {
		return "", false
	}
	sum := sha256.Sum256([]byte(token))

	m.mu.Lock()
	defer m.mu.Unlock()
	ent, ok := m.sessions[sum]
	if !ok {
		return "", false
	}
	if !m.now().Before(ent.expiresAt) {
		delete(m.sessions, sum)
		return "", false
	}
	return ent.username, true
}

// ExpiresAt 返回指定会话令牌的过期时间；令牌不存在或为空时返回零值与 false。
// 供上层测试与诊断使用，不延长会话有效期。
func (m *SessionManager) ExpiresAt(token string) (time.Time, bool) {
	if token == "" {
		return time.Time{}, false
	}
	sum := sha256.Sum256([]byte(token))
	m.mu.Lock()
	defer m.mu.Unlock()
	ent, ok := m.sessions[sum]
	if !ok {
		return time.Time{}, false
	}
	return ent.expiresAt, true
}

// Delete 注销指定会话令牌。
func (m *SessionManager) Delete(token string) {
	if token == "" {
		return
	}
	sum := sha256.Sum256([]byte(token))
	m.mu.Lock()
	delete(m.sessions, sum)
	m.mu.Unlock()
}

// RevokeAll 立即使全部既有会话失效（用于改密或关闭认证后）。
func (m *SessionManager) RevokeAll() {
	m.mu.Lock()
	clear(m.sessions)
	m.mu.Unlock()
}

func (m *SessionManager) pruneLocked(now time.Time) {
	for k, v := range m.sessions {
		if !now.Before(v.expiresAt) {
			delete(m.sessions, k)
		}
	}
}

// LoginLimiter 按客户端 IP 提供滑动窗口防暴力破解限流（含在途并发校验占位）。
type LoginLimiter struct {
	mu       sync.Mutex
	failures map[string][]time.Time
	inflight map[string]int
	window   time.Duration
	maxFails int
	now      func() time.Time
}

// NewLoginLimiter 创建默认限流器（5 分钟内最多允许 10 次失败）。
func NewLoginLimiter() *LoginLimiter {
	return &LoginLimiter{
		failures: make(map[string][]time.Time),
		inflight: make(map[string]int),
		window:   defaultWindow,
		maxFails: defaultMaxFails,
		now:      time.Now,
	}
}

// Allow 判断给定 IP 当前是否允许继续尝试登录，不允许时返回建议等待时长。
func (l *LoginLimiter) Allow(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.allowLocked(ip, l.now())
}

func (l *LoginLimiter) allowLocked(ip string, now time.Time) (bool, time.Duration) {
	ts := l.pruneIPLocked(ip, now)
	if len(ts)+l.inflight[ip] < l.maxFails {
		return true, 0
	}
	if len(ts) == 0 {
		return false, time.Second
	}
	retryAfter := ts[0].Add(l.window).Sub(now)
	if retryAfter < time.Second {
		retryAfter = time.Second
	}
	return false, retryAfter
}

// TryBegin 原子校验是否允许发起登录并在允许时计入在途占位，防止并发绕过限流。
func (l *LoginLimiter) TryBegin(ip string) (bool, time.Duration) {
	l.mu.Lock()
	defer l.mu.Unlock()
	ok, wait := l.allowLocked(ip, l.now())
	if !ok {
		return false, wait
	}
	l.inflight[ip]++
	return true, 0
}

// LoginResult 区分登录校验结果与提前取消。
type LoginResult int

const (
	LoginCanceled LoginResult = iota
	LoginFailed
	LoginSucceeded
)

// End 释放在途占位，只有通过校验的登录才会清空失败计数。
func (l *LoginLimiter) End(ip string, result LoginResult) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.inflight[ip] > 1 {
		l.inflight[ip]--
	} else {
		delete(l.inflight, ip)
	}
	switch result {
	case LoginSucceeded:
		delete(l.failures, ip)
	case LoginFailed:
		l.recordFailureLocked(ip, l.now())
	}
}

// RecordFailure 记录一次登录失败。
func (l *LoginLimiter) RecordFailure(ip string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.recordFailureLocked(ip, l.now())
}

func (l *LoginLimiter) recordFailureLocked(ip string, now time.Time) {
	if _, exists := l.failures[ip]; !exists && len(l.failures) >= defaultMaxIPs {
		for k := range l.failures {
			l.pruneIPLocked(k, now)
		}
		// 满表时仅淘汰最近一次活动最早的 IP，避免全清重置所有活跃封禁。
		for len(l.failures) >= defaultMaxIPs {
			var oldestIP string
			var oldestLast time.Time
			first := true
			for k, v := range l.failures {
				if len(v) == 0 {
					oldestIP = k
					break
				}
				last := v[len(v)-1]
				if first || last.Before(oldestLast) {
					oldestIP = k
					oldestLast = last
					first = false
				}
			}
			if oldestIP == "" {
				break
			}
			delete(l.failures, oldestIP)
		}
	}
	ts := l.pruneIPLocked(ip, now)
	l.failures[ip] = append(ts, now)
}

// Reset 在登录成功后清空对应 IP 的失败计数。
func (l *LoginLimiter) Reset(ip string) {
	l.mu.Lock()
	delete(l.failures, ip)
	l.mu.Unlock()
}

func (l *LoginLimiter) pruneIPLocked(ip string, now time.Time) []time.Time {
	cutoff := now.Add(-l.window)
	list := l.failures[ip]
	if len(list) == 0 {
		return nil
	}
	keep := list[:0]
	for _, t := range list {
		if t.After(cutoff) {
			keep = append(keep, t)
		}
	}
	if len(keep) == 0 {
		delete(l.failures, ip)
		return nil
	}
	l.failures[ip] = keep
	return keep
}
