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

// waitStopped 等执行者走完整个停止流程(含 finish 的退出自检与日志落盘)。
//
// 只供主协程(WaitForSystemExit 的 defer)使用:主协程一返回进程就退出,不能先于
// 还在执行的保存返回。Stopped 是停止流程的最后一条语句(见 stop),轮询它即等全部
// 完成——等状态,不持锁。
func waitStopped() {
	for phase.Get() < phase.Stopped {
		time.Sleep(10 * time.Millisecond)
	}
}

// SignalReload 重新加载系统信号 kill -10 pid
var SignalReload syscall.Signal = 0xa

// GCSummaryTime 报告性能摘要时间间隔
var GCSummaryTime time.Duration = time.Second * 300

func WaitForSystemExit() {
	ch := make(chan os.Signal, 1)
	timer := time.NewTimer(GCSummaryTime)
	defer func() {
		if stop() {
			return //本协程就是执行者,全程已走完
		}
		waitStopped()
	}()
	defer timer.Stop()
	ctx, cancel := scc.WithCancel()
	defer cancel()
	// 注意: SIGKILL 不可被用户态捕获(staticcheck SA1016),不应出现在 signal.Notify 里
	signal.Notify(ch, syscall.SIGINT, syscall.SIGHUP, syscall.SIGQUIT, syscall.SIGTERM, SignalReload)
	for {
		select {
		case sig := <-ch:
			if stopped := signalNotify(sig); stopped {
				return
			}
		case <-timer.C:
			gcSummaryLogs()
			timer.Reset(GCSummaryTime)
		case <-ctx.Done():
			return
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
		reload()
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
