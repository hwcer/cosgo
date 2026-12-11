package scc

import (
	"context"
	"fmt"
	"runtime/debug"
	"sync"
	"sync/atomic"
	"time"
)

// handle 处理函数类型，接收一个上下文参数
type handle func(context.Context)

// defaultCatchError 默认的错误捕获函数,将错误打印到控制台。
func defaultCatchError(err error) {
	fmt.Printf("%v", err)
}

// New 创建一个新的 SCC 实例。ctx 为 nil 时使用 context.Background()。
func New(ctx context.Context) *SCC {
	if ctx == nil {
		ctx = context.Background()
	}
	s := &SCC{Catch: defaultCatchError, WaitGroup: sync.WaitGroup{}}
	s.Context, s.cancel = context.WithCancel(ctx)
	s.WaitGroup.Add(1)
	return s
}

// SCC 协程控制器，用于管理和控制Go协程的生命周期
type SCC struct {
	sync.WaitGroup                    // 嵌入的WaitGroup，用于等待所有协程结束
	stop           int32              // 停止标记，用于原子操作
	cancel         context.CancelFunc // 取消函数，用于取消所有子上下文
	Catch          func(error)        // 异常捕获函数，默认控制台打印
	Context        context.Context    // 根上下文
	handle         []func()           // 服务器关闭时执行的函数列表
}

// GO 启动一个普通的协程。
// 不使用标准库WaitGroup.Go(Go1.25+):其内部对panic的处理是跳过Done并原样重抛,
// 计数永不归零;手动Add/defer Done在panic展开时仍会执行Done,行为更可控。
// 注意: Add(1) 必须在 go 之前执行,否则主线程 Wait 可能看到计数 0 提前返回。
func (s *SCC) GO(f func()) {
	s.WaitGroup.Go(func() {
		f()
	})
}

// CGO 启动一个带有取消通道的协程。
func (s *SCC) CGO(f handle) {
	s.WaitGroup.Go(func() {
		ctx, cancel := s.WithCancel()
		defer cancel()
		f(ctx)
	})
}

// SGO 启动一个使用 recover 保护的协程,防止主进程崩溃。
// recover必须在f(ctx)的直接调用栈上:panic先被这里捕获并交由Catch上报,
// 不会到达WaitGroup层面(否则进程崩溃)。cosnet的readMsg/writeMsg等大量依赖此保护。
func (s *SCC) SGO(f handle) {
	s.WaitGroup.Go(func() {
		defer func() {
			if e := recover(); e != nil {
				s.Catch(fmt.Errorf("%v\n%v", e, string(debug.Stack())))
			}
		}()
		ctx, cancel := s.WithCancel()
		defer cancel()
		f(ctx)
	})
}

// Ticker 启动一条轮询协程：每 interval 触发一次 f，返回的 CancelFunc 可单独停掉这一条
// 轮询（与关服互不影响；与关服、协程退出时的 defer cancel 重复调用安全）。
// f 的单次 panic 由 Try 就地 recover 上报、只废当轮——防护必须落在循环体内：
// 协程级的 recover 是一次性兜底，语义是吞掉 panic 并让协程退出，业务循环被一次 panic
// 带走后就再无人驱动（进程还活着、轮询已死）。首轮在 interval 之后；f 收到的是本条
// 轮询自己的 ctx，停轮询即取消；关服时在途的当轮计入 WaitGroup，Wait 会等它做完。
func (s *SCC) Ticker(interval time.Duration, f handle) context.CancelFunc {
	ctx, cancel := s.WithCancel()
	s.WaitGroup.Go(func() {
		defer cancel()
		t := time.NewTicker(interval)
		defer t.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-t.C:
				s.Try(ctx, f)
			}
		}
	})
	return cancel
}

// Try 在当前 goroutine 同步执行 f，使用 recover 保护：f 的 panic 被 Catch 上报、不外泄。
// ctx 由调用方给定（Ticker 传轮询自己的 ctx；手写循环的 tick 体也可传协程 ctx 用它包工作函数）。
// 与 GO/CGO/SGO 不同，本函数不启动新 goroutine、不动 WaitGroup。
func (s *SCC) Try(ctx context.Context, f handle) {
	defer func() {
		if e := recover(); e != nil {
			s.Catch(fmt.Errorf("%v\n%v", e, string(debug.Stack())))
		}
	}()
	f(ctx)
}

// Wait 阻塞等待所有协程结束,timeout=0 表示无限等待。
// 只能在主进程中调用;在 SCC 启动的协程内调用会自己等自己,死循环。
func (s *SCC) Wait(timeout time.Duration) (err error) {
	if timeout == 0 {
		s.WaitGroup.Wait()
	} else {
		err = s.Timeout(timeout, func() error {
			s.WaitGroup.Wait()
			return nil
		})
	}
	return
}

// Cancel 关闭所有协程。已关闭过返回 false,首次关闭返回 true。
func (s *SCC) Cancel() bool {
	if !atomic.CompareAndSwapInt32(&s.stop, 0, 1) {
		return false
	}
	s.WaitGroup.Done()
	s.cancel()
	for _, fn := range s.handle {
		fn()
	}
	return true
}

// Trigger 注册一个在服务器关闭时执行的函数。
// 调用假定:Trigger 在启动阶段单线程注册;Cancel 由 CAS 保证只执行一次。
// 已 Cancel 后再调用 Trigger 会被直接丢弃,不做追加(避免与 Cancel 遍历 handle 切片产生 race)。
func (s *SCC) Trigger(f func()) {
	if atomic.LoadInt32(&s.stop) != 0 {
		return
	}
	s.handle = append(s.handle, f)
}

// Stopped 返回是否已经关闭。
func (s *SCC) Stopped() bool {
	// stop 仅在 scc.Cancel(关服流程)写入,业务请求期只读——
	// 竞争窗口仅在关服瞬间,后果可接受(最坏多执行一拍),不为它拖累所有读。
	// 字段字长对齐,普通读在本平台是安全的
	return s.stop > 0
}

// Deadline 返回上下文的截止时间。
func (s *SCC) Deadline() (deadline time.Time, ok bool) {
	return s.Context.Deadline()
}

// WithCancel 创建带取消功能的子上下文。
func (s *SCC) WithCancel() (context.Context, context.CancelFunc) {
	return context.WithCancel(s.Context)
}

// WithTimeout 创建带超时功能的子上下文。
func (s *SCC) WithTimeout(t time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(s.Context, t)
}

// WithValue 基于 SCC 的根上下文创建带键值对的子上下文。
// 签名对齐 stdlib: 参数仅为 key/val。若需基于自定义父 context,
// 直接使用 context.WithValue(parent, key, val) 即可。
func (s *SCC) WithValue(key, val any) context.Context {
	return context.WithValue(s.Context, key, val)
}
