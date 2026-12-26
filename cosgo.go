package cosgo

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/logger"
)

var modules []Module

// Use 注册模块。🔴 仅限 cosgo.Start 之前调用:Starting 期间 append 会与 Start 的
// 模块遍历竞争,这里按 Init 级判定(比 Sealed 更严),封板前后调用只 Alert 提示并忽略
func Use(mods ...Module) {
	if phase.Get() != phase.Init {
		phase.Alert("cosgo.Use(%v)", len(mods))
		return
	}
	modules = append(modules, mods...)
}
func Range(f func(Module) bool) {
	for _, mod := range modules {
		if !f(mod) {
			return
		}
	}
}

// Start 启动应用。启动完成后才接受 Close，阻塞模式下继续监听信号并等待退出。
func Start(waitForSystemExit bool, mods ...Module) {
	if !phase.CompareAndSet(phase.Init, phase.Starting) {
		return
	}
	modules = append(modules, mods...)
	defer func() {
		// 启动主动中止（例如 Process 返回 false）时由 Start 收尾。
		if phase.CompareAndSet(phase.Starting, phase.Stopped) {
			finish()
		}
	}()

	var err error
	if err = Config.Init(); err != nil {
		logger.Fatal("Config.Init err:%v", err)
	}
	if err = helps(); err != nil {
		logger.Fatal("helps err:%v", err)
	}
	if err = writePidFile(); err != nil {
		logger.Fatal("writePidFile err:%v", err)
	}

	logger.Info("App Starting")
	if err = emit(EventTypBegin, true); err != nil {
		logger.Fatal("App Start error:%v", err)
		return
	}
	//=========================加载模块=============================
	if err = pprofStart(); err != nil {
		logger.Fatal("pprofStart err:%v", err)
	}
	for _, v := range modules {
		if err = v.Init(); err != nil {
			logger.Fatal("mod[%v] init err:%v", v.Id(), err)
		} else {
			logger.Info("mod[%v] init", v.Id())
		}
	}
	if err = emit(EventTypLoaded, true); err != nil {
		logger.Fatal("App Start error:%v", err)
		return
	}
	//自定义进程
	if Options.Process != nil && !Options.Process() {
		return
	}
	//=========================启动信息=============================
	showConfig()
	//=========================启动模块=============================
	for _, v := range modules {
		if err = v.Start(); err != nil {
			logger.Fatal("mod[%v] start err:%v", v.Id(), err)
		} else {
			logger.Info("mod[%v] start", v.Id())
		}
	}
	if err = emit(EventTypStarted, true); err != nil {
		logger.Fatal("App Start error:%v", err)
		return
	}

	// 启动事件全部返回后封板，此时才允许关机。
	phase.Set(phase.Started)
	Options.Banner()

	if waitForSystemExit {
		WaitForSystemExit()
	}
}

// Close 异步发起关机。启动未完成、已有一轮关机在执行或已退出时返回 false。
// true 表示本次请求已受理。
// 模块关闭失败后可再次调用。主协程可通过 WaitForSystemExit 等待退出。
func Close() bool {
	if !closing.CompareAndSwap(false, true) {
		return false
	}
	from := phase.Get()
	switch from {
	case phase.Started:
		phase.Set(phase.Stopping)
	case phase.Stopping:
		// 上一轮关闭失败，只重试失败的模块。
	default:
		closing.Store(false)
		return false
	}
	go stop(from)
	return true
}

func showConfig() {
	var log []string
	log = append(log, "Show App Config\n========================================================================")
	log = append(log, fmt.Sprintf(">> App : %v", Name()))
	pidFile := ""
	if enablePidFile {
		pidFile = Config.GetString(AppConfigNamePidFile)
	} else {
		pidFile = "Disable"
	}
	log = append(log, fmt.Sprintf(">> Pid : %v", pidFile))

	log = append(log, fmt.Sprintf(">> Path : %v", Dir()))
	logsDir := Config.GetString(AppConfigNameLogsPath)
	if logsDir == "" {
		logsDir = "Console"
	}
	log = append(log, fmt.Sprintf(">> Logs : %v", logsDir))
	log = append(log, fmt.Sprintf(">> Version : %v", Version))
	log = append(log, fmt.Sprintf(">> Runtime GO:%v  CPU:%v  Pid:%v", runtime.Version(), runtime.NumCPU(), os.Getpid()))
	log = append(log, "========================================================================")
	logger.Info(strings.Join(log, "\n"))
}

// closing 只标记本轮关闭是否正在执行。失败后保留 Stopping，允许下一轮重试。
var closing atomic.Bool
var pendingClose []Module

// stop 独立于全局 SCC 执行，避免等待自身退出。
func stop(from phase.Type) {
	defer closing.Store(false)

	if from == phase.Started {
		_ = emit(EventTypStopping, false)
		logger.Info("App will stop")
		pendingClose = slices.Clone(modules)
		slices.Reverse(pendingClose)
	}

	// 原地保留失败项，重试顺序不变，已经关闭的模块不重复调用。
	failed := pendingClose[:0]
	for _, m := range pendingClose {
		if err := closeModule(m); err != nil {
			logger.Error("mod[%v] close err:%v", m.Id(), err)
			failed = append(failed, m)
		} else {
			logger.Info("mod [%v] stopped", m.Id())
		}
	}
	pendingClose = failed
	if len(failed) > 0 {
		logger.Alert("仍有 %d 个模块关闭失败，等待下一次退出信号或 Close 重试", len(failed))
		return
	}
	pendingClose = nil

	// 模块关闭可能需要等待全局执行池中的已准入任务。全部成功后再停止执行池。
	scc.Cancel()
	if err := scc.Wait(0); err != nil {
		logger.Warn("App Stop Error:%v", err)
	}
	finish()
	phase.Set(phase.Stopped)
}

func finish() {
	_ = pprofClose()
	if err := deletePidFile(); err != nil {
		logger.Warn("App delete pid file err:%v", err)
	}
	logger.Info("App Closed")
	_ = emit(EventTypStopped, false)
	_ = logger.Close()
}

func closeModule(m Module) (err error) {
	defer func() {
		if e := recover(); e != nil {
			err = fmt.Errorf("panic: %v", e)
		}
	}()
	return m.Close()
}
