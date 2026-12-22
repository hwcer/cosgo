package cosgo

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"
	"sync"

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

// Start 应用程序启动
// @param waitForSystemExit 阻塞模式等待系统关闭系统，程序不会直接退出
// @param mods 需注册的模块

func Start(waitForSystemExit bool, mods ...Module) {
	modules = append(modules, mods...)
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
	if !phase.CompareAndSet(phase.Init, phase.Starting) {
		return
	}
	// 启动中途返回仍由 Start 收尾。进入 Started 后交给 stop，
	// 非阻塞启动返回时进程仍在运行，不能提前发停止事件或关日志。
	started := false
	defer func() {
		if !started {
			finish()
		}
	}()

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
		if !phase.Is(phase.Starting) {
			return
		}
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

	// sealEvents 启动完成后封板(由 Cosgo.Start 在 EventTypStarted 发完后调用)。
	// 封板时钟统一由 phase 包承载,session 等其他需要封板的模块直接读 phase.Sealed(),
	// 根包不再级联调用各自的 Seal* 函数
	//启动完成,推进 phase 至 Started:封板时钟统一由 phase 承载,
	started = phase.CompareAndSet(phase.Starting, phase.Started)
	if !started {
		return
	}
	//事件表根/session、业务自定义的"仅启动期注册"守卫都直接读 phase.Sealed(),
	//不再需要根包逐一级联调用各自的 Seal* 函数(见 phase 包)
	Options.Banner()

	if waitForSystemExit {
		WaitForSystemExit()
	}
}

// Close 外部关闭程序。与停服信号共用同一个停止流程(见 stop):只执行一次,
// 多处同时调用时都等这一次走完才返回。
// 🔴 不要在 EventTypStopping、EventTypStopped 的监听器或模块 Close 里调用:那时停止流程
// 正在执行,再调用会等它自己走完,永远返回不了
func Close() bool {
	return stop()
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

// stopOnce 停止流程只执行一次。sync.Once 保证后到的调用方在 Do 里等先到者的函数返回,
// 所以后到者返回时整个停止流程(含模块 Close、scc.Wait)已经走完。
//
// 🔴 后到者不能直接返回:停服信号与 Close() 可能同时到达,WaitForSystemExit 在主协程
// defer stop(),主协程一返回进程就可能退出,
// 先到者还在执行的 EventTypStopping 监听器(业务落库)会被拦腰截断
var stopOnce sync.Once

// stop 正常停止流程为 EventTypStopping → scc.Cancel → 逆序 Module.Close → scc.Wait。
//
// EventTypStopping 在 scc.Cancel 之前发出:此时协程、模块、监听都还在运行,业务可以在这里
// 停止受理、做完已受理的工作、把数据存好。监听器执行多久就阻塞多久,cosgo 不设时限,
// 时限由监听器自己控制;监听器返回的错误按 Fatal 级记日志(见 emit),不中断停止流程
func stop() (stopped bool) {
	stopOnce.Do(func() {
		started := phase.CompareAndSet(phase.Started, phase.Stopping)
		if started {
			_ = emit(EventTypStopping, false)
		} else {
			// 未完成启动，不对半初始化模块广播保存事件。
			phase.Set(phase.Stopping)
		}
		scc.Cancel()
		logger.Info("App will stop")
		// 模块同步逆序关闭，之后才 Wait。早期退出时有些模块尚未 Start，
		// 不能把 Start 和 Close 当作 WaitGroup 的 Add / Done 配对。
		for _, module := range slices.Backward(modules) {
			closeModule(module)
		}
		if err := scc.Wait(0); err != nil {
			logger.Warn("App Stop Error:%v", err)
		}
		phase.Set(phase.Stopped)
		if started {
			finish()
		}
	})
	return true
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

func closeModule(m Module) {
	defer func() {
		if err := recover(); err != nil {
			logger.Info("mod[%v] close err:%v", m.Id(), err)
		}
	}()
	if err := m.Close(); err != nil {
		logger.Info("mod[%v] close err:%v", m.Id(), err)
	} else {
		logger.Info("mod [%v] stopped", m.Id())
	}
}
