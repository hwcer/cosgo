package cosgo

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"testing/synctest"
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

type retryCloseModule struct {
	stopOrderModule
	close func() error
}

func (m *retryCloseModule) Close() error { return m.close() }

type startupModule struct{ stopOrderModule }

func (m *startupModule) Init() error  { m.record("init"); return nil }
func (m *startupModule) Start() error { m.record("start"); return nil }

func TestSignalRetriesFailedModules(t *testing.T) {
	oldModules, oldEvents, oldSCC, oldPhase := modules, events, scc.Default, phase.Get()
	t.Cleanup(func() {
		_ = logger.SetOutput(logger.Console.Name(), logger.Console)
		modules, events, scc.Default = oldModules, oldEvents, oldSCC
		phase.Set(oldPhase)
		pendingClose = nil
	})
	synctest.Test(t, func(t *testing.T) {
		phase.Set(phase.Init)
		events = make(map[EventType][]EventFunc)
		scc.Default = scc.New(context.Background())
		var stopping, stopped, success, failures, panics int
		On(EventTypStopping, func() error { return errors.New("通知失败") })
		On(EventTypStopping, func() error { stopping++; return nil })
		On(EventTypStopped, func() error { stopped++; return nil })
		release := make(chan struct{})
		modules = []Module{
			&stopOrderModule{record: func(string) { success++ }},
			&retryCloseModule{close: func() error {
				panics++
				if panics == 1 {
					panic("close panic")
				}
				return nil
			}},
			&retryCloseModule{close: func() error {
				failures++
				if failures == 1 {
					<-release
					return errors.New("close failed")
				}
				return nil
			}},
		}
		phase.Set(phase.Started)
		signals := make(chan os.Signal)
		done := make(chan struct{})
		go func() { waitForSignals(signals); close(done) }()
		signals <- syscall.SIGTERM
		synctest.Wait()
		signals <- syscall.SIGTERM // 本轮仍在执行，不能并发关闭，也不应排队重试。
		synctest.Wait()
		close(release)
		synctest.Wait()
		time.Sleep(time.Minute)
		if !phase.Is(phase.Stopping) || scc.Stopped() || stopping != 1 || stopped != 0 ||
			failures != 1 || panics != 1 || success != 1 {
			t.Fatalf("应停在 Stopping 等待信号，阶段 %v，事件 %d/%d，调用 %d/%d/%d", phase.Get(), stopping, stopped, failures, panics, success)
		}
		signals <- syscall.SIGTERM
		<-done
		if !phase.Is(phase.Stopped) || !scc.Stopped() || stopping != 1 || stopped != 1 ||
			failures != 2 || panics != 2 || success != 1 {
			t.Fatalf("应只重试失败的模块，阶段 %v，事件 %d/%d，调用 %d/%d/%d", phase.Get(), stopping, stopped, failures, panics, success)
		}
	})
}

// SCC 内可发起关机。首个请求立即返回 true，后续请求被拒，主协程等到收尾完成。
func TestConcurrentClose(t *testing.T) {
	oldModules, oldEvents, oldSCC, oldPhase := modules, events, scc.Default, phase.Get()
	t.Cleanup(func() {
		_ = logger.SetOutput(logger.Console.Name(), logger.Console)
		modules, events, scc.Default = oldModules, oldEvents, oldSCC
		phase.Set(oldPhase)
	})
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
	scc.CGO(func(ctx context.Context) {
		<-ctx.Done()
		record("cancel")
	})
	checking, checked := make(chan struct{}), make(chan struct{})
	On(EventTypStopped, func() error {
		// finish 前移:事件触发时全流程已尽、只差 Stopped 推进,合法状态是 Stopping
		if phase.Get() < phase.Stopping {
			t.Errorf("退出核对时阶段为 %v", phase.Get())
		}
		record("stopped")
		close(checking)
		<-checked
		return nil
	})
	phase.Set(phase.Started)

	accepted := make(chan bool, 1)
	scc.CGO(func(context.Context) { accepted <- Close() })
	select {
	case ok := <-accepted:
		if !ok || !phase.Is(phase.Stopping) {
			t.Fatalf("应在返回前受理关机并停止准入，accepted=%v phase=%v", ok, phase.Get())
		}
	case <-time.After(5 * time.Second):
		t.Fatal("SCC 内的 Close 不应等待关机完成")
	}
	select {
	case <-entered:
	case <-time.After(5 * time.Second):
		t.Fatal("Close 没有发出 EventTypStopping")
	}

	// 执行期间的后到者:立即返回 false,不阻塞
	late := func() (got bool, waited bool) {
		res := make(chan bool, 1)
		go func() { res <- Close() }()
		select {
		case got = <-res:
		case <-time.After(200 * time.Millisecond):
			waited = true
		}
		return
	}
	if got, blocked := late(); blocked {
		t.Fatal("后到者在先到者走完之前被阻塞")
	} else if got {
		t.Fatal("后到者不应是执行者")
	}

	close(release)
	select {
	case <-checking:
	case <-time.After(5 * time.Second):
		t.Fatal("未进入退出核对")
	}

	// 退出核对期间(finish 未完、Stopped 未推进):后到者仍立即 false;
	// waitForSignals(主协程等待)必须等到 Stopped 才返回
	if got, blocked := late(); blocked {
		t.Fatal("核对期间的后到者被阻塞")
	} else if got {
		t.Fatal("核对期间的后到者不应是执行者")
	}
	waitDone := make(chan struct{})
	go func() { waitForSignals(nil); close(waitDone) }()
	select {
	case <-waitDone:
		t.Fatal("执行者未走完(Stopped 未推进)时 waitForSignals 提前返回")
	case <-time.After(50 * time.Millisecond):
	}
	close(checked)
	select {
	case <-waitDone:
	case <-time.After(5 * time.Second):
		t.Fatal("SCC 发起关闭后主协程没有返回")
	}
	const want = "stopping,close,cancel,stopped"
	if got := joined(); got != want {
		t.Fatalf("停止时序应为 %s，实际 %s", want, got)
	}
	if !scc.Stopped() || !phase.Is(phase.Stopped) {
		t.Fatalf("走完之后 scc.Stopped=%v phase=%v", scc.Stopped(), phase.Get())
	}

	//走完之后再调用:立即返回 false,不再执行
	if Close() {
		t.Fatal("已走完的流程不应再有执行者")
	}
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
		for _, m := range []string{"blocking", "async", "early"} {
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
	switch mode {
	case "early":
		if Close() || !phase.Is(phase.Init) || closing.Load() || scc.Stopped() {
			t.Fatal("启动前应拒绝关闭并保持 Init")
		}
		var calls []string
		newMod := func(name string) Module {
			return &startupModule{stopOrderModule{record: func(step string) {
				if step != "close" && (Close() || !phase.Is(phase.Starting) || closing.Load()) {
					t.Errorf("%s %s 期间应拒绝关闭并保持 Starting", name, step)
				}
				calls = append(calls, name+" "+step)
			}}}
		}
		On(EventTypStarted, func() error {
			accepted := make(chan bool, 1)
			go func() { accepted <- Close() }()
			if <-accepted || !phase.Is(phase.Starting) || closing.Load() {
				t.Error("启动事件尚未结束时应拒绝并发关闭")
			}
			calls = append(calls, "started")
			return nil
		})
		On(EventTypStopping, func() error { calls = append(calls, "stopping"); return nil })
		Start(false, newMod("first"), newMod("second"))
		if !phase.Is(phase.Started) || scc.Stopped() || !Exist(pid) || !Close() {
			t.Fatal("启动期间被拒的请求不应影响正常启动和后续关机")
		}
		WaitForSystemExit()
		const want = "first init,second init,first start,second start,started,stopping,second close,first close"
		if got := strings.Join(calls, ","); got != want {
			t.Fatalf("启停顺序应为 %s，实际 %s", want, got)
		}
	case "blocking":
		SetBanner(func() { Close() })
		Start(true)
	default:
		Start(false)
		if stopped != 0 || !phase.Is(phase.Started) || !Exist(pid) {
			t.Fatal("非阻塞启动提前执行收尾")
		}
		if !Close() {
			t.Fatal("非阻塞启动后应可发起关机")
		}
		WaitForSystemExit()
	}
	if stopped != 1 || !phase.Is(phase.Stopped) || Exist(pid) {
		t.Fatalf("退出核对次数 %d，终态 %v，进程文件残留 %v", stopped, phase.Get(), Exist(pid))
	}
}
