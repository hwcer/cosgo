package cosgo

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/logger"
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
// 🔴 第三条有依赖方:停服信号与 Close() 同时到达时,主协程若立即返回就会
// 进程退出,先到者还在执行的 EventTypStopping 监听器(业务落库)被截断。
func TestStopOnce(t *testing.T) {
	oldModules, oldEvents, oldSCC := modules, events, scc.Default
	t.Cleanup(func() {
		_ = logger.SetOutput(logger.Console.Name(), logger.Console)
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
	checking, checked := make(chan struct{}), make(chan struct{})
	On(EventTypStopped, func() error {
		if !phase.Is(phase.Stopped) {
			t.Errorf("退出核对时阶段为 %v", phase.Get())
		}
		record("stopped")
		close(checking)
		<-checked
		return nil
	})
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
	select {
	case <-checking:
	case <-time.After(5 * time.Second):
		t.Fatal("未进入退出核对")
	}
	select {
	case <-first:
		t.Fatal("退出核对期间先到者提前返回")
	case <-second:
		t.Fatal("退出核对期间后到者提前返回")
	case <-time.After(50 * time.Millisecond):
	}
	close(checked)
	for name, ch := range map[string]chan struct{}{"先到": first, "后到": second} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s的调用方没有返回", name)
		}
	}
	const want = "stopping,cancel,close,stopped"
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

// 用子进程隔离启动参数、全局日志和信号监听。
func TestStartShutdown(t *testing.T) {
	mode := os.Getenv("COSGO_TEST_START_MODE")
	if mode == "" {
		for _, m := range []string{"blocking", "async"} {
			cmd := exec.Command(os.Args[0], "-test.run=^TestStartShutdown$", "-test.timeout=10s")
			cmd.Env = append(os.Environ(), "COSGO_TEST_START_MODE="+m)
			cmd.Dir = t.TempDir()
			if out, err := cmd.CombinedOutput(); err != nil {
				t.Fatalf("%s 启停失败 %v\n%s", m, err, out)
			}
		}
		return
	}
	os.Args = os.Args[:1]
	pid := filepath.Join(t.TempDir(), "app.pid")
	Config.Set(AppConfigNamePidFile, pid)
	Config.Set(AppConfigNameLogsPath, "")
	stopped := 0
	drained := make(chan struct{})
	scc.CGO(func(ctx context.Context) {
		<-ctx.Done()
		close(drained)
	})
	On(EventTypStopped, func() error {
		stopped++
		select {
		case <-drained:
		default:
			t.Error("协程尚未退出")
		}
		return nil
	})
	if mode == "blocking" {
		SetBanner(func() { go Close() })
		Start(true)
	} else {
		Start(false)
		if stopped != 0 || !phase.Is(phase.Started) || !Exist(pid) {
			t.Fatal("非阻塞启动提前执行收尾")
		}
		Close()
	}
	if stopped != 1 || !phase.Is(phase.Stopped) || Exist(pid) {
		t.Fatalf("退出核对次数 %d，终态 %v，进程文件残留 %v", stopped, phase.Get(), Exist(pid))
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
