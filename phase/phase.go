// Package phase 应用服务状态的唯一事实源。
//
// 记录"当前启动到哪一步"(Init→Starting→Started→Stopping→Stopped),由 cosgo.Start/stop
// 驱动推进;维护开关(Maintain)与阶段同源存放,两者合成「进程是否提供服务」的完整事实。
// 各模块"仅启动期注册"类 API(事件表、保留键黑名单等)的封板守卫直接读
// 这里——新增需要封板的模块时,调 phase.Sealed() 判断即可,不再依赖根包在 Start 里
// 级联调用各自的 Seal* 函数。
//
// 服务窗口(Serviceable/Available)把「阶段 → 谁还能被服务」的映射收口在本包:
// 状态链再变(改名/增态)只改这两个实现,依赖模块零改动。
//
// 🔴 本包是叶子依赖:只允许 import logger,被 cosgo 根包/session/任意下游模块引用,
// 不许反向依赖任何业务包(否则会构成 import 环)。
package phase

import (
	"sync/atomic"

	"github.com/hwcer/logger"
)

// Type 应用启动阶段
type Type int32

const (
	Init     Type = iota //构造期/未启动
	Starting             //Start 执行中:模块逐个 Init/Start,监听类模块已可受理请求
	Started              //启动完成——🔴 封板点:仅启动期注册自此拒绝
	Stopping             //停止中:EventTypStopping 已广播,保存类监听器执行完毕后 scc 才 Cancel
	Stopped              //已停止

	// 保留旧阶段名，已有模块可以独立升级。
	Closing = Stopping
	Closed  = Stopped
)

var names = map[Type]string{
	Init:     "Init",
	Starting: "Starting",
	Started:  "Started",
	Stopping: "Stopping",
	Stopped:  "Stopped",
}

func (t Type) String() string {
	if s, ok := names[t]; ok {
		return s
	}
	return "Phase(" + itoa(int32(t)) + ")"
}

func itoa(v int32) string {
	if v == 0 {
		return "0"
	}
	neg := v < 0
	if neg {
		v = -v
	}
	var b [12]byte
	i := len(b)
	for v > 0 {
		i--
		b[i] = byte('0' + v%10)
		v /= 10
	}
	if neg {
		i--
		b[i] = '-'
	}
	return string(b[i:])
}

var (
	current     atomic.Int32
	maintaining atomic.Bool
	restricted  atomic.Bool
)

// Set 推进阶段(由 cosgo.Start/stop 驱动;业务模块一般只读不写)
func Set(t Type) {
	current.Store(int32(t))
}

// CompareAndSet 从 old 迁移到 new:当前恰为 old 才推进并返回 true。
// 启动与关闭并发时，防止启动方把已经停止的阶段改回 Started。
func CompareAndSet(old, next Type) bool {
	return current.CompareAndSwap(int32(old), int32(next))
}

// Get 当前阶段
func Get() Type {
	return Type(current.Load())
}

// Is 当前是否恰好处于阶段 t
func Is(t Type) bool {
	return Get() == t
}

// Sealed 是否已越过封板点(Started/Stopping/Stopped 均视为已封板,关闭期的注册
// 同样必须拒绝):各模块"仅启动期注册"的统一守卫。
//
// ⚠️ 封板点在 cosgo.Start 的模块全部 Start、EventTypStarted 发完之后——模块 Start
// 已开始受理请求而封板尚未发生的毫秒级尾窗内,Emit×On 并发写裸 map 仍是 fatal
// 竞争,契约依旧是"监听器只允许在包 init 或 Module.Init 期注册",本包只是把
// 拦截时刻做成全局一致的时钟,并不放宽注册窗口
func Sealed() bool {
	return Get() >= Started
}

// Maintain 维护开关(进程级):不传参只查询,传参则置位后返回新值。
//
// 维护=不对客户端提供服务;内部访问(GM/master/调试)不受影响——维护往往就是
// 为了做这些内部操作。原属 yyds players,与启动阶段同源后 social/share 这类
// 无玩家容器的进程也能读同一个开关。
func Maintain(v ...bool) bool {
	if len(v) > 0 {
		maintaining.Store(v[0])
	}
	return maintaining.Load()
}

// Restrict 提前限制开关，默认关闭。仅影响客户端路由准入，不改变维护和生命周期状态。
func Restrict(v ...bool) bool {
	if len(v) > 0 {
		restricted.Store(v[0])
	}
	return restricted.Load()
}

// Serviceable 客户端服务窗口:仅 Started。
// Starting(模块半初始化)与 Stopping/Stopped(停服)一律不对外。
// 注意**不含维护开关**——维护是独立维度,由调用侧(如 yyds Serviceable 的
// ErrServerMaintain 映射)叠加,这里只回答生命周期窗口。
func Serviceable() bool {
	return Is(Started)
}

// Available 内部服务窗口:Stopping 之前(启动后段+运行期)。
// 维护不影响内部访问;Stopping 起新访问拒绝,已在途的调用由停服流程
// (yyds players.Flush)等待其自然收尾。
func Available() bool {
	return Get() < Stopping
}

// Alert 封板后的统一拒绝提示:各模块守卫复用同一文案格式,日志里可一眼识别
// "运行期操作被忽略"这一类误用
func Alert(api string, args ...any) {
	logger.Alert("%v after server started(phase=%v): 仅启动期操作,本次调用已忽略", append([]any{api, Get()}, args...)...)
}
