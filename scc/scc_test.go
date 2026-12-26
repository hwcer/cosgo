package scc

import (
	"context"
	"fmt"
	"sync/atomic"
	"testing"
	"time"
)

func TestCancel_Idempotent(t *testing.T) {
	s := New(nil)
	if !s.Cancel() || s.Cancel() {
		t.Fatal("只有首次 Cancel 应返回 true")
	}
	if !s.Stopped() || s.Context.Err() != context.Canceled {
		t.Fatal("Cancel 应标记停止并取消根上下文")
	}
	if err := s.Wait(time.Second); err != nil {
		t.Fatal(err)
	}
}

func TestName(t *testing.T) {
	CGO(test)
	CGO(testClose)
	_ = Wait(0)
}

// Ticker 的防护必须落在循环体内：单轮 panic 只废当轮，下一轮照常触发；
// Cancel 后协程退出、Wait 不挂。
func TestTicker(t *testing.T) {
	s := New(context.Background())
	s.Catch = func(error) {} //别把测试里的故意 panic 打到控制台
	var n atomic.Int32
	fired := make(chan struct{}, 1)
	s.Ticker(10*time.Millisecond, func(context.Context) {
		switch n.Add(1) {
		case 2:
			panic("boom") //第二轮炸：只废当轮
		case 3, 4:
			select {
			case fired <- struct{}{}:
			default:
			}
		}
	})
	select {
	case <-fired:
	case <-time.After(2 * time.Second):
		t.Fatal("panic 后轮询不再触发——防护没有落在循环体内")
	}
	s.Cancel()
	if err := s.Wait(time.Second); err != nil {
		t.Fatalf("Cancel 后轮询协程未退出: %v", err)
	}
}

// 返回的 CancelFunc 只停自己这条：停后不再触发，Wait 不挂。
func TestTickerCancel(t *testing.T) {
	s := New(context.Background())
	s.Catch = func(error) {}
	var n atomic.Int32
	stopped := make(chan struct{})
	cancel := make(chan context.CancelFunc, 1)
	cancel <- s.Ticker(10*time.Millisecond, func(context.Context) {
		if n.Add(1) == 3 {
			(<-cancel)() //第三轮自己停自己，通道保证回调拿到已初始化的取消函数
			close(stopped)
		}
	})
	select {
	case <-stopped:
	case <-time.After(2 * time.Second):
		t.Fatal("轮询没有触发到第三轮")
	}
	base := n.Load()
	time.Sleep(50 * time.Millisecond)
	if n.Load() != base {
		t.Fatalf("CancelFunc 停掉后仍在触发: %d -> %d", base, n.Load())
	}
	s.Cancel()
	if err := s.Wait(time.Second); err != nil {
		t.Fatalf("Cancel 后轮询协程未退出: %v", err)
	}
}

func test(ctx context.Context) {
	t := time.NewTicker(time.Second)
	for {
		select {
		case <-ctx.Done():
			fmt.Printf("Ticker退出了\n")
			return
		case <-t.C:
			fmt.Printf("test Ticker\n")
		}
	}

}

func testClose(ctx context.Context) {
	time.AfterFunc(time.Second*5, func() {
		r := Cancel()
		fmt.Printf("倒计时结束，关闭程序:%v\n", r)
	})
}
