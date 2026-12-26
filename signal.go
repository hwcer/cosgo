package cosgo

import (
	"os"
	"os/signal"
	"runtime"
	"syscall"
	"time"

	"github.com/hwcer/cosgo/phase"
	"github.com/hwcer/cosgo/scc"
	"github.com/hwcer/logger"
)

// SignalReload 重新加载系统信号 kill -10 pid
var SignalReload syscall.Signal = 0xa

// GCSummaryTime 报告性能摘要时间间隔
var GCSummaryTime time.Duration = time.Second * 300

// WaitForSystemExit 由主协程监听退出信号并等待关机完成。不能在全局 SCC 的协程内等待。
func WaitForSystemExit() {
	ch := make(chan os.Signal, 1)
	signal.Notify(ch, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTERM, SignalReload)
	defer signal.Stop(ch)
	waitForSignals(ch)
}

// 模块关闭失败时继续监听，重复请求统一由 Close 判断。
func waitForSignals(ch <-chan os.Signal) {
	done := scc.Default.Context.Done()
	timer := time.NewTimer(GCSummaryTime)
	defer timer.Stop()
	for !phase.Is(phase.Stopped) {
		select {
		case sig := <-ch:
			if signalNotify(sig) {
				Close()
			}
		case <-done:
			// 外部直接取消 SCC 时仍触发关闭。只处理一次，避免已关闭的通道空转。
			done = nil
			if phase.Get() < phase.Stopping {
				Close()
			}
		case <-timer.C:
			if done != nil {
				gcSummaryLogs()
				timer.Reset(GCSummaryTime)
			}
		}
		// SCC 取消后仍需等执行者完成模块收尾和日志落盘。
		if done == nil {
			timer.Reset(10 * time.Millisecond)
		}
	}
}

// 系统信号监控
// syscall.SIGINT 控制台按下 CTRL+C
// syscall.SIGHUP 关闭控制台，无论是否以服务模式启动，程序都会收到这个信号，使用nohup 启动避免程序退出
// syscall.SIGQUIT 退出
// syscall.SIGTERM  kill 无参数时默认信号
// 注意: SIGKILL 不可被程序捕获,这里不处理,由操作系统直接强制终止。
func signalNotify(sig os.Signal) (stopped bool) {
	logger.Info("收到信号：%v\n", sig)
	switch sig {
	case SignalReload:
		if phase.Get() < phase.Stopping {
			reload()
		}
	case syscall.SIGHUP:
		SIGHUP()
	case syscall.SIGINT, syscall.SIGQUIT, syscall.SIGTERM:
		stopped = true
	default:
		logger.Info("receive signal:%v", sig)
	}
	return
}

// SIGHUP 关闭控制台
func SIGHUP() {
	logger.Info("停止控制台输出")
	logger.Console.Disable.Store(true)
}

func gcSummaryLogs() {
	runtime.GC()
	logger.Info("GOROUTINE:%v", runtime.NumGoroutine())
}
