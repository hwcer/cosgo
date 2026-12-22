package cosgo

import (
	"fmt"
	"os"
	"runtime"
	"slices"
	"strings"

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

// Close 外部关闭程序,返回本次调用是否为执行者(见 stop):true=本次调用执行了停止,
// false=已有停止在进行(立即返回,不等待不重入)。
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

// stop 尝试执行停止流程,返回本次调用是否为执行者(2026-12-22 F9 定稿:纯状态,无 Once/channel)。
//
// 正常序列:EventTypStopping 广播(仅从 Started 进入)→ scc.Cancel → 逆序模块 Close
// → scc.Wait → finish()(退出自检与日志)→ **phase.Set(Stopped) 为最后一条语句**——
// Stopped 即「停止流程全部完成」,等待者只看 phase,无旁路完成位。
//
// 执行者由 phase CAS 裁决:后到者直接返回 false,不等不阻塞——等待是主协程
// (WaitForSystemExit,见 signal.go)的职责;其它调用方(含模块 Close/监听器内误调)
// 立即返回,不存在旧版「等自己走完」的自锁陷阱。
//
// EventTypStopping 在 scc.Cancel 之前发出:此时协程、模块、监听都还在运行,业务可以在这里
// 停止受理、做完已受理的工作、把数据存好。监听器执行多久就阻塞多久,cosgo 不设时限,
// 时限由监听器自己控制;监听器返回的错误按 Fatal 级记日志(见 emit),不中断停止流程。
//
// ⚠ 启动期(Starting 段)调用可能与 Start 的 Starting→Started 迁移撞车:CAS 失败返回
// false,本次停止请求落空,调用方重试即可;主协程路径不会遇到(其 stop 只在 Start
// 完成后的信号循环退出时执行)。从 Init/Starting 进入的关闭不广播 Stopping(半初始
// 化模块无保存语义),收尾 finish 由 Start 的 defer 补上(见 Start)。
func stop() bool {
	from := phase.Get()
	if from >= phase.Stopping {
		return false //已有停止在进行:本次调用不是执行者
	}
	if !phase.CompareAndSet(from, phase.Stopping) {
		return false
	}
	if from == phase.Started {
		_ = emit(EventTypStopping, false)
	}
	scc.Cancel()
	logger.Info("App will stop")
	for _, module := range slices.Backward(modules) {
		closeModule(module)
	}
	if err := scc.Wait(0); err != nil {
		logger.Warn("App Stop Error:%v", err)
	}
	if from == phase.Started {
		finish() //退出自检、EventTypStopped、logger.Close()
	}
	phase.Set(phase.Stopped) //🔴 最后一条:含 finish 全部完成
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
