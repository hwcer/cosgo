package cosgo

import (
	"github.com/hwcer/logger"
)

// Reload 模块重载接口，实现此接口的模块支持运行时重载
type Reload interface {
	// Reload 模块重载，在应用收到重载信号时调用
	// 此阶段主要进行模块的配置重新加载、状态刷新等操作
	Reload() error
}

func reload() {
	defer func() {
		if err := recover(); err != nil {
			logger.Error(err)
		}
		logger.Info("Reload Config Finish\n")
	}()
	logger.Info("Start reload Config\n")
	//先重读配置文件本体再广播/重载模块：模块的 Reload 靠 Unmarshal cosgo.Config
	//拿新值，跳过这步它们只会拿到启动时的旧缓存（2026-12-23 修「热更不重读
	//toml」缺口）。解析失败=本次热更中止，Alert 留痕，进程带着旧值继续跑。
	if err := Config.Reload(); err != nil {
		logger.Alert("reload config error,热更中止:%v", err)
		return
	}
	_ = emit(EventTypReload, false) //重载开始:先于各模块 Reload
	for _, m := range modules {
		if r, ok := m.(Reload); ok {
			if err := r.Reload(); err != nil {
				logger.Info("[%v]reload error:%v\n", m.Id(), err)
			}
		}
	}
	_ = emit(EventTypReloaded, false) //重载完成:监听者读到的是各模块重载后的新状态
}
