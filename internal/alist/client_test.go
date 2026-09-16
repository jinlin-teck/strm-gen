package alist

import (
	"context"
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

// 取消的等待者不应把调度窗口继续向后推：撤销预留后，后续请求按原计划时刻放行。
func TestThrottleCancelRollsBackReservation(t *testing.T) {
	c := New("https://alist.example.com", "token", 100, "ua")
	ctx := context.Background()

	// 占住第一个窗口：lastReq = t0，下一请求需等到 t0+100ms。
	if err := c.throttle(ctx); err != nil {
		t.Fatalf("first throttle failed: %v", err)
	}

	// 第二个请求预约 t0+100ms，但在 30ms 时取消；其预留应被撤销。
	cancelCtx, cancel := context.WithCancel(ctx)
	time.AfterFunc(30*time.Millisecond, cancel)
	if err := c.throttle(cancelCtx); err != context.Canceled {
		t.Errorf("expected context.Canceled, got %v", err)
	}

	// 若预留未撤销，本请求会被推到 t0+200ms；撤销后应在 t0+100ms 附近放行。
	start := time.Now()
	if err := c.throttle(ctx); err != nil {
		t.Fatalf("third throttle failed: %v", err)
	}
	if elapsed := time.Since(start); elapsed > 90*time.Millisecond {
		t.Errorf("cancelled reservation still occupies schedule window, waited %v", elapsed)
	}
}
