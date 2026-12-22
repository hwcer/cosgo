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

// TestConcurrentClose 停止流程的四条约定(2026-12-22 F9 执行者语义):
//   - EventTypStopping 先于 scc.Cancel，取消后才关闭模块。
//   - 只执行一次:phase CAS 裁决执行者,后到者立即返回 false,不重入。
//   - 非执行者不等待——Close() 在监听器/模块 Close 里误调也只是返回 false,无自锁。
//   - 等待是主协程的职责(waitStopped):执行者没走到 Stopped(最后一条语句)之前
//     它不返回——主协程一返回进程就退出,不能先于保存。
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
	scc.Trigger(func() { record("cancel") })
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

	execRes := make(chan bool, 1)
	first := make(chan struct{})
	go func() { execRes <- Close(); close(first) }()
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
	// waitStopped(主协程等待)必须等到 Stopped 才返回
	if got, blocked := late(); blocked {
		t.Fatal("核对期间的后到者被阻塞")
	} else if got {
		t.Fatal("核对期间的后到者不应是执行者")
	}
	waitDone := make(chan struct{})
	go func() { waitStopped(); close(waitDone) }()
	select {
	case <-waitDone:
		t.Fatal("执行者未走完(Stopped 未推进)时 waitStopped 提前返回")
	case <-time.After(50 * time.Millisecond):
	}
	close(checked)
	for name, ch := range map[string]chan struct{}{"执行者": first, "主协程等待": waitDone} {
		select {
		case <-ch:
		case <-time.After(5 * time.Second):
			t.Fatalf("%s没有返回", name)
		}
	}
	if got := <-execRes; !got {
		t.Fatal("先到的调用方应为执行者")
	}
	const want = "stopping,cancel,close,stopped"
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
		On(EventTypStopping, func() error {
			t.Error("启动期间关闭不应触发停服保存")
			return nil
		})
		On(EventTypStarted, func() error {
			// Started 事件尚未发完，启动流程不能把关闭后的阶段改回 Started。
			Close()
			return nil
		})
		SetBanner(func() { t.Error("关闭后不应宣告启动成功") })
		Start(true)
	case "blocking":
		SetBanner(func() { go Close() })
		Start(true)
	default:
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
		phase.Set(oldPhase)
	}()
	for _, from := range []phase.Type{phase.Init, phase.Starting} {
		phase.Set(from)
		scc.Default = scc.New(nil)
		events = make(map[EventType][]EventFunc)
		closed := 0
		modules = []Module{&stopOrderModule{record: func(string) { closed++ }}}
		On(EventTypStopping, func() error { t.Error("启动未完成就触发保存"); return nil })
		if !Close() {
			t.Fatalf("从 %v 关闭时首个调用方应为执行者", from)
		}
		if Close() {
			t.Fatal("第二个调用方不应是执行者")
		}
		if closed != 1 || !scc.Stopped() || !phase.Is(phase.Stopped) {
			t.Fatalf("从 %v 关闭失败，模块关闭 %d 次，终态 %v", from, closed, phase.Get())
		}
	}
}
