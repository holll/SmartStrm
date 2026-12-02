package driver

import (
	"context"
	"errors"
	"testing"
	"testing/synctest"
	"time"
)

// TestRateLimiterInterval 单 goroutine 连续 wait：相邻请求间隔 ≥ interval
func TestRateLimiterInterval(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 30 * time.Millisecond
		l := &rateLimiter{interval: interval}
		start := time.Now()
		for i := range 4 {
			if err := l.wait(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got, want := time.Since(start), time.Duration(i)*interval; got != want {
				t.Errorf("请求 %d 在 %v 放行，预期 %v", i, got, want)
			}
		}
	})
}

// TestRateLimiterConcurrent 并发 wait：各请求按预留槽位串行通过
func TestRateLimiterConcurrent(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const interval = 20 * time.Millisecond
		l := &rateLimiter{interval: interval}
		done := make(chan time.Duration, 8)
		start := time.Now()
		for range cap(done) {
			go func() {
				if err := l.wait(t.Context()); err != nil {
					t.Errorf("等待限速槽位: %v", err)
				}
				done <- time.Since(start)
			}()
		}
		for i := range cap(done) {
			if got, want := <-done, time.Duration(i)*interval; got != want {
				t.Errorf("并发槽位 %d 在 %v 放行，预期 %v", i, got, want)
			}
		}
	})
}

// TestRateLimiterContextCancel 等待期间 ctx 取消应立即返回
func TestRateLimiterContextCancel(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		l := &rateLimiter{interval: time.Second}
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if err := l.wait(ctx); err != nil {
			t.Fatal(err)
		}
		done := make(chan error, 1)
		go func() { done <- l.wait(ctx) }()
		const delay = 30 * time.Millisecond
		start := time.Now()
		synctest.Sleep(delay)
		select {
		case err := <-done:
			t.Fatalf("取消前 wait 已返回: %v", err)
		default:
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("wait 预期返回 context.Canceled，得到 %v", err)
		}
		if elapsed := time.Since(start); elapsed != delay {
			t.Errorf("取消后不应继续等待槽位，耗时 %v", elapsed)
		}
	})
}

// TestSharedLimiter 同一 base 共享同一限速器实例
func TestSharedLimiter(t *testing.T) {
	a := NewOpenList("https://alist.example.com/", "tok")
	b := NewOpenList("https://alist.example.com", "tok")
	if a.limiter != b.limiter {
		t.Error("同一 base 应共享限速器")
	}
	c := NewOpenList("https://other.example.com", "tok")
	if a.limiter == c.limiter {
		t.Error("不同 base 不应共享限速器")
	}
}
