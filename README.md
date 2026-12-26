# cosgo

> ⚠️ **本项目由 AI 接管维护,不建议碳基生物阅读代码。**
>
> 若必须阅读,请做好心理准备: 注释可能比代码还长,`this` 命名约定,少数位置存在"明知不标准但刻意保留"的历史选择。
> 同时也请理解: **代码风格一致性 > 追新**,机器审美下一些 Go 1.22+ 特性(`range over int`、`slices.Contains` 等)未被引入是刻意的。

---

cosgo 是一个 Go 应用脚手架 + 通用工具底座。它负责:

- **应用生命周期**:模块化启动/关闭、信号处理、配置、PID 文件、pprof、热重载
- **运行时底座**:路由注册、数据序列化、会话、存储、反射元数据、并发控制
- **工具集**:随机数、UUID、时间、切片、字节操作、加密、zset 排行榜

## 子模块索引

| 模块 | 职责 | 文档 |
|------|------|------|
| `registry/` | 路由注册 + 基数树匹配 + 反射服务/方法注册 | [README](registry/README.md) |
| `schema/` | 结构体元数据 + 字段访问缓存 + 并发安全解析 | [README](schema/README.md) |
| `binder/` | 序列化(JSON/XML/YAML/Form/Protobuf/Msgpack/Bytes) | - |
| `session/` | 会话管理,内存 / Redis 后端 | [README](session/README.md) |
| `storage/` | 桶式对象存储 + O(1) 索引回收 | [README](storage/README.md) |
| `scc/` | goroutine 生命周期 + 超时 + 守护协程 | - |
| `values/` | 通用值容器 `*Message` 错误载体 | - |
| `zset/` | 跳表 + 字典双维护的有序集合 | [README](zset/README.md) |
| `random/` | crypto/rand 随机字符串 + math/rand 概率工具 | - |
| `request/` | HTTP 请求辅助 + OAuth1 签名 | - |
| `utils/` | 地址/字节/加密/时间轮 | - |
| `times/` | 时间格式 + 周期计算 | - |
| `await/`、`safety/`、`slice/`、`uuid/`、`redis/` | 同名领域的零依赖工具 | - |

## 根包文件

```
cosgo.go    模块注册/启动入口
config.go   基于 viper 的配置层
events.go   启停与热重载事件广播(Begin/Loaded/Started/Stopping/Stopped/Reload/Reloaded)
signal.go   SIGINT/SIGHUP/SIGQUIT/SIGTERM/SIGUSR1 处理
module.go   Module 接口定义
init.go     应用初始化骨架
options.go  全局选项表
pidfile.go  原子写入的 PID 文件
pprof.go    独立 mux 的 pprof 服务器(避免污染 DefaultServeMux)
reload.go   SIGUSR1 触发的配置热重载
```

## 快速开始

```go
package main

import (
    "github.com/hwcer/cosgo"
    "github.com/hwcer/logger"
)

type MyModule struct{}

func (m *MyModule) Id() string      { return "mymodule" }
func (m *MyModule) Init() error     { logger.Info("init");  return nil }
func (m *MyModule) Start() error    { logger.Info("start"); return nil }
func (m *MyModule) Close() error    { logger.Info("close"); return nil }

func main() {
    cosgo.Use(&MyModule{})
    cosgo.Start(true) // true = 阻塞等信号
}
```

## Module 接口

```go
type Module interface {
    Id() string
    Init() error     // 应用启动,顺序调用
    Start() error    // 所有 Init 完成后,顺序调用
    Close() error    // 收到退出信号,逆序调用
}
```

## 生命周期事件

```go
cosgo.On(cosgo.EventTypStarted, func() error {
    logger.Info("app ready")
    return nil
})
```

事件列表:
- `EventTypBegin` — 启动入口
- `EventTypLoaded` — 所有 `Init` 完成
- `EventTypStarted` — 所有 `Start` 完成(服务就绪)
- `EventTypStopping` — 进程从 `Started` 进入 `Stopping` 时同步通知一次。监听器报错会记录日志，不能阻止关机。
  此时协程、模块、监听都还在运行，业务在这里停止受理、做完已受理的工作、把数据存好。监听器执行多久就阻塞多久，
  cosgo 不设时限；返回的错误按 Fatal 级记日志，不中断停止流程
- `EventTypStopped` — 所有 `Close` 完成
- `EventTypReload` — `SIGUSR1` 触发热重载：**重载开始**，先于各模块 `Reload`（如 yyds options 在此重读配置文件，供模块重载使用）
- `EventTypReloaded` — 热重载**完成**：全部模块 `Reload` 之后发出，监听者读到的是重载后的新状态（如按新配置表增量注册）。
  ⚠ 某个模块 `Reload` 失败只记日志、不中断，本事件照常发出——监听者自己判断状态是否真的变了

## 配置

```go
cosgo.Config.SetDefault("server.port", 8080)
port := cosgo.Config.GetInt("server.port")
```

优先级(高→低):运行时 `Set` > CLI flags > 环境变量 > 配置文件 > 默认值。

**日志级别**:未显式设置时,`debug=true` → `LevelDebug`(最详细),`debug=false` → `LevelInfo`(生产降噪)。

## pprof

只在 `config.pprof` 配置了地址时才启动,并且走**独立 mux**(不污染 `http.DefaultServeMux`),防止业务服务意外暴露 `/debug/pprof`。

```yaml
pprof: "127.0.0.1:6060"  # 通常仅监听本地
```

## 信号

| 信号 | 行为 |
|------|------|
| `SIGINT` / `SIGQUIT` / `SIGTERM` | 触发优雅关闭 |
| `SIGHUP` | 关闭控制台输出 |
| `SIGUSR1` (0xa) | 配置热重载：发 `EventTypReload` → 各模块 `Reload` → 发 `EventTypReloaded` |

`SIGKILL` 无法捕获(OS 直接杀进程),程序不感知。

## 信号处理顺序(优雅关闭)

```
收到 SIGINT、SIGQUIT、SIGTERM 或调用 cosgo.Close()
  → 首次进入 phase.Stopping，发出 EventTypStopping
  → 逆序调用 Module.Close()
    → 有失败项，保持 Stopping，等待下一次退出信号或 Close()
    → 全部成功，scc.Cancel() 并等待协程清理完毕
  → 删除进程文件，发出 EventTypStopped，关闭日志
  → 进入 phase.Stopped
```

已启动的进程进入 `Stopping` 后不再恢复服务。正在关闭时重复请求直接忽略。一轮结束后，返回错误或发生 panic 的模块会在下一次关闭时按原顺序重试，成功的模块不再调用。停止事件只做通知，必须阻止退出的操作放在模块的 `Close()` 中。模块应能在全局 SCC 取消前完成关闭。

`cosgo.Close()` 异步发起关机，返回 true 表示本次请求已受理。仅在 `Started` 或上一轮关机失败后的 `Stopping` 阶段受理。全局 SCC 中的协程也可以直接调用，随后应及时返回。

`Start(true)` 等待关机完成，模块关闭失败时继续监听信号。使用 `Start(false)` 时，主协程可调用 `cosgo.WaitForSystemExit()` 监听信号并等待退出。不要在全局 SCC 中等待退出。

`Init` 和 `Starting` 期间调用 `Close()` 会返回 false，请求不会排队。所有 `EventTypStarted` 监听器返回后才进入 `Started`。系统退出信号从进入 `WaitForSystemExit()` 时开始监听。

## 贡献

欢迎 Issue 和 PR。代码风格遵循仓库已有约定(`this` receiver、特定 godoc 风格),请**不要**为了迎合现代 Go linter 而大改。

## 许可证

MIT
