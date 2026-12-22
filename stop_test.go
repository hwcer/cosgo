package cosgo

import (
	"context"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
)

type stopOrderModule struct {
	record func(string)
}

func (m *stopOrderModule) Id() string   { return "stop-order" }
func (m *stopOrderModule) Init() error  { return nil }
func (m *stopOrderModule) Start() error { return nil }
func (m *stopOrderModule) Close() error { m.record("close"); return nil }

// TestStopOnce 停止流程的三条约定:
//   - EventTypStopping 先于 scc.Cancel，取消后才关闭模块。
//   - 只执行一次;
//   - 后到的调用方等先到者走完整个流程才返回。
//
// 🔴 第三条有依赖方:停服信号与 Close() 同时到达时,主协程若立即返回就会走 Start 的收尾、
// 进程退出,先到者还在执行的 EventTypStopping 监听器(业务落库)被截断。
func TestStopOnce(t *testing.T) {
	oldModules, oldEvents, oldSCC := modules, events, scc.Default
	t.Cleanup(func() {
		modules, events, scc.Default = oldModules, oldEvents, oldSCC
		stopOnce = sync.Once{}
		phase.Set(phase.Init)
	})
	stopOnce = sync.Once{}
	phase.Set(phase.Init)
	scc.Default = scc.New(context.Background())
	events = make(map[EventType][]EventFunc)

	var mu sync.Mutex
	var log []string
	record := func(s string) {
		mu.Lock()
		defer mu.Unlock()
		log = append(log, s)
	}
	joined := func() string {
		mu.Lock()
		defer mu.Unlock()
		return strings.Join(log, ",")
	}
	modules = []Module{&stopOrderModule{record: record}}

	entered, release := make(chan struct{}), make(chan struct{})
	On(EventTypStopping, func() error {
		record("stopping")
		if scc.Stopped() || !phase.Is(phase.Stopping) {
			t.Errorf("停止监听执行时阶段为 %v，scc.Stopped=%v", phase.Get(), scc.Stopped())
		}
		close(entered)
		<-release
		return nil
	})
	scc.Trigger(func() { record("cancel") })
	phase.Set(phase.Started)

	first, second := make(chan struct{}), make(chan struct{})
	go func() { Close(); close(first) }()
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Close 没有发出 EventTypStopping")
	}
	go func() { Close(); close(second) }()
	select {
	case <-second:
		t.Fatal("后到的调用方在先到者走完之前就返回了")
	case <-time.After(200 * time.Millisecond):
	}

	close(release)
	for name, ch := range map[string]chan struct{}{"先到": first, "后到": second} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s的调用方没有返回", name)
		}
	}
	const want = "stopping,cancel,close"
	if got := joined(); got != want {
		t.Fatalf("停止时序应为 %s，实际 %s", want, got)
	}
	if !scc.Stopped() || !phase.Is(phase.Stopped) {
		t.Fatalf("走完之后 scc.Stopped=%v phase=%v", scc.Stopped(), phase.Get())
	}

	//走完之后再调用:立即返回,不再执行
	Close()
	if got := joined(); got != want {
		t.Fatalf("停止流程执行了不止一次: %v", got)
	}
	if EventTypStopping.String() != "EventTypStopping" {
		t.Fatalf("事件名: %v", EventTypStopping.String())
	}
}

func TestEarlyClose(t *testing.T) {
	oldModules, oldEvents, oldSCC, oldPhase := modules, events, scc.Default, phase.Get()
	defer func() {
		modules, events, scc.Default = oldModules, oldEvents, oldSCC
		stopOnce = sync.Once{}
		phase.Set(oldPhase)
	}()
	for _, from := range []phase.Type{phase.Init, phase.Starting} {
		stopOnce = sync.Once{}
		phase.Set(from)
		scc.Default = scc.New(nil)
		events = make(map[EventType][]EventFunc)
		closed := 0
		modules = []Module{&stopOrderModule{record: func(string) { closed++ }}}
		On(EventTypStopping, func() error { t.Error("启动未完成就触发保存"); return nil })
		Close()
		Close()
		if closed != 1 || !scc.Stopped() || !phase.Is(phase.Stopped) {
			t.Fatalf("从 %v 关闭失败，模块关闭 %d 次，终态 %v", from, closed, phase.Get())
		}
	}
}
