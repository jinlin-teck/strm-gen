package alist

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestThrottle(t *testing.T) {
	c := New("https://alist.example.com", "token", 50, "ua")
	ctx := context.Background()

	start := time.Now()
	if err := c.throttle(ctx); err != nil {
		t.Fatalf("first throttle failed: %v", err)
	}
	if err := c.throttle(ctx); err != nil {
		t.Fatalf("second throttle failed: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 40*time.Millisecond {
		t.Errorf("throttle elapsed %v, expected >= 40ms", elapsed)
	}

	// 测试 context 取消立即退出
	cancelCtx, cancel := context.WithCancel(context.Background())
	cancel()
	err := c.throttle(cancelCtx)
	if err != context.Canceled {
		t.Errorf("expected context.Canceled, got %v", err)
	}
}

// 取消的等待者不应把调度窗口继续向后推，也不得清零既有间隔保护：撤销预留后，后续请求在 t0+100ms 附近放行。
func TestThrottleCancelRollsBackReservation(t *testing.T) {
	c := New("https://alist.example.com", "token", 100, "ua")
	ctx := context.Background()

	// 占住第一个窗口：lastReq = t0，下一请求需等到 t0+100ms。
	t0 := time.Now()
	if err := c.throttle(ctx); err != nil {
		t.Fatalf("first throttle failed: %v", err)
	}

	// 第二个请求预约 t0+100ms，但在 30ms 时取消；其预留应被撤销。
	cancelCtx, cancel := context.WithCancel(ctx)
	time.AfterFunc(30*time.Millisecond, cancel)
	if err := c.throttle(cancelCtx); err != context.Canceled {
		t.Errorf("expected context.Canceled, got %v", err)
	}

	// 若未保留原间隔，本请求会在 ~30ms 立即放行；若预留未撤销，则会被推到 t0+200ms。
	if err := c.throttle(ctx); err != nil {
		t.Fatalf("third throttle failed: %v", err)
	}
	total := time.Since(t0)
	if total < 90*time.Millisecond {
		t.Errorf("cancelled reservation cleared wait window, finished in %v (want >= 90ms)", total)
	}
	if total > 160*time.Millisecond {
		t.Errorf("cancelled reservation still occupies schedule window, finished in %v (want <= 160ms)", total)
	}
}

func TestNewNormalizesBaseURLAndEmptyFailsFast(t *testing.T) {
	c := New("  http://alist.example.com///  ", "tok", 0, "ua")
	if c.BaseURL() != "http://alist.example.com" {
		t.Fatalf("BaseURL() = %q, want %q", c.BaseURL(), "http://alist.example.com")
	}
	c2 := New("  alist.example.com/  ", "tok", 0, "ua")
	if c2.BaseURL() != "https://alist.example.com" {
		t.Fatalf("BaseURL() = %q, want %q", c2.BaseURL(), "https://alist.example.com")
	}

	empty := New("   ", "tok", 0, "ua")
	if empty.BaseURL() != "" {
		t.Fatalf("empty BaseURL() = %q, want empty", empty.BaseURL())
	}
	if _, err := empty.Me(context.Background()); err == nil {
		t.Fatal("expected error for empty base_url")
	}
}

func TestDoRetryBehavior(t *testing.T) {
	cases := []struct {
		name      string
		failMode  string
		wantTries int32
		wantErr   bool
	}{
		{name: "http 429 retries", failMode: "http429", wantTries: 2},
		{name: "http 500 retries", failMode: "http500", wantTries: 2},
		{name: "envelope 429 retries", failMode: "code429", wantTries: 2},
		{name: "envelope 500 retries", failMode: "code500", wantTries: 2},
		{name: "truncated body retries", failMode: "eof", wantTries: 2},
		{name: "envelope 401 does not retry", failMode: "code401", wantTries: 1, wantErr: true},
		{name: "envelope 403 does not retry", failMode: "code403", wantTries: 1, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				n := attempts.Add(1)
				if n == 1 {
					switch tc.failMode {
					case "http429":
						w.WriteHeader(http.StatusTooManyRequests)
						return
					case "http500":
						w.WriteHeader(http.StatusInternalServerError)
						return
					case "code429":
						_ = json.NewEncoder(w).Encode(map[string]any{"code": 429, "message": "too many requests"})
						return
					case "code500":
						_ = json.NewEncoder(w).Encode(map[string]any{"code": 500, "message": "internal error"})
						return
					case "eof":
						w.Header().Set("Content-Length", "100")
						_, _ = w.Write([]byte(`{"code":200`))
						if f, ok := w.(http.Flusher); ok {
							f.Flush()
						}
						if hj, ok := w.(http.Hijacker); ok {
							conn, _, err := hj.Hijack()
							if err == nil {
								_ = conn.Close()
							}
						}
						return
					case "code401":
						_ = json.NewEncoder(w).Encode(map[string]any{"code": 401, "message": "unauthorized"})
						return
					case "code403":
						_ = json.NewEncoder(w).Encode(map[string]any{"code": 403, "message": "forbidden"})
						return
					}
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"code": 200, "data": map[string]any{"base_path": "/root"}})
			}))
			defer srv.Close()

			c := New(srv.URL, "tok", 0, "ua")
			bp, err := c.Me(context.Background())
			if tc.wantErr {
				if err == nil {
					t.Fatal("expected error, got nil")
				}
			} else {
				if err != nil {
					t.Fatalf("unexpected error: %v", err)
				}
				if bp != "/root" {
					t.Fatalf("base_path = %q, want /root", bp)
				}
			}
			if got := attempts.Load(); got != tc.wantTries {
				t.Fatalf("attempts = %d, want %d", got, tc.wantTries)
			}
		})
	}
}
