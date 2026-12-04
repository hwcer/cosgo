package cosgo

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"

	"github.com/hwcer/logger"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

// 其他模块可以使用pflag设置额外的参数
// Config 值读取优先级
// 1. overrides  use Config.Set()
// 2. flags
// 3. env. variables
// 4. config file
// 5. key/value store
// 6. defaults

const LoggerFileName = "file"

var Config = &config{Viper: viper.New()}

type config struct {
	*viper.Viper
	init atomic.Int32
}

func (this *config) Flags(name, shorthand string, value any, usage string) any {
	switch v := value.(type) {
	case string:
		return pflag.StringP(name, shorthand, v, usage)
	case bool:
		return pflag.BoolP(name, shorthand, v, usage)
	case int:
		return pflag.IntP(name, shorthand, v, usage)
	case int8:
		return pflag.Int8P(name, shorthand, v, usage)
	case int16:
		return pflag.Int16P(name, shorthand, v, usage)
	case int32:
		return pflag.Int32P(name, shorthand, v, usage)
	case int64:
		return pflag.Int64P(name, shorthand, v, usage)
	case uint:
		return pflag.UintP(name, shorthand, v, usage)
	case uint8:
		return pflag.Uint8P(name, shorthand, v, usage)
	case uint16:
		return pflag.Uint16P(name, shorthand, v, usage)
	case uint32:
		return pflag.Uint32P(name, shorthand, v, usage)
	case uint64:
		return pflag.Uint64P(name, shorthand, v, usage)
	case float32:
		return pflag.Float32P(name, shorthand, v, usage)
	case float64:
		return pflag.Float64P(name, shorthand, v, usage)
	default:
		logger.Fatal("unknown type")
	}
	return nil
}

func (this *config) Init() (err error) {
	if !this.init.CompareAndSwap(0, 1) {
		return nil
	}
	pflag.Parse()
	appName := Name()
	if err = this.BindPFlags(pflag.CommandLine); err != nil {
		return err
	}
	//是否重新设置了工作目录
	dir := Config.GetString(AppWorkerDir)
	if dir == "" || strings.TrimSuffix(dir, "/") == "." {
		Config.Set(AppWorkerDir, Config.GetString(AppBinDir))
	}

	ext := Config.GetString(AppConfigNameConfigFileExt)
	//通过基础配置读取  config.toml
	if f, exist := configExist(Abs("config"), ext); exist {
		this.SetConfigFile(f)
		if err = this.MergeInConfig(); err != nil {
			return err
		}
	}
	//通过程序名称读取 ${appName}.toml
	if f, exist := configExist(appName, ext); exist {
		this.SetConfigFile(f)
		if err = this.MergeInConfig(); err != nil {
			return err
		}
	}
	//通过启动参数
	if configFile := this.GetString(AppConfigNameConfigFileName); configFile != "" {
		if s := filepath.Ext(configFile); s == "" {
			configFile = strings.Join([]string{configFile, ext}, ".")
		}
		f := Abs(configFile)
		this.SetConfigFile(f)
		if err = this.MergeInConfig(); err != nil {
			return err
		}
	}

	debug := this.GetBool(AppDebug)
	if this.IsSet(AppConfigNameLogsLevel) {
		level := this.GetInt32(AppConfigNameLogsLevel)
		logger.SetLevel(logger.Level(level))
	} else if debug {
		// dev 模式默认最详细
		logger.SetLevel(logger.LevelDebug)
	} else {
		// 生产模式默认 Info+,避免 Debug/Trace 噪音
		logger.SetLevel(logger.LevelInfo)
	}

	//设置pidFile
	if pidFile := this.GetString(AppConfigNamePidFile); pidFile != "" {
		file := Abs(pidFile)
		stat, osErr := os.Stat(file)
		//pid文件不存在是正常情况,由writePidFile创建;其余错误才中断启动
		if osErr != nil && !os.IsNotExist(osErr) {
			return osErr
		}
		if osErr == nil && stat.IsDir() {
			file = filepath.Join(file, appName+".pid")
		}
		this.Set(AppConfigNamePidFile, file)
	}
	//设置日志
	if logsPath := this.GetString(AppConfigNameLogsPath); logsPath != "" {
		logsPath = Abs(logsPath)
		_, osErr := os.Stat(logsPath)
		if osErr != nil && !os.IsExist(osErr) {
			if err = os.MkdirAll(logsPath, 0777); err != nil {
				return
			}
		}
		this.Set(AppConfigNameLogsPath, logsPath)
		logsFile := logger.NewFile(logsPath)
		logsFile.SetFileName(logsFileNameFormatter)
		logsFile.SetFileSize(100)
		if err = logger.SetOutput(LoggerFileName, logsFile); err != nil {
			return
		}
	}
	return
}

func configExist(name, ext string) (f string, exist bool) {
	if strings.Contains(name, ".") {
		f = name
	} else {
		f = strings.Join([]string{name, ext}, ".")
	}
	f = Abs(f)
	stat, err := os.Stat(f)
	if err == nil && !stat.IsDir() {
		exist = true
	}
	return
}

func logsFileNameFormatter() (name, backup string, expire int64) {
	_, backup, expire = logger.FileNameFormatterDefault()
	//日志名跟随配置名：多进程同机部署用 --config server_1.toml 区分实例，
	//日志也按配置名分文件（server_1.log），不再全挤在 appName 一个文件里；
	//未指定 --config 时回落程序名（单进程/本地开发形态不变）
	base := Name()
	if f := Config.GetString(AppConfigNameConfigFileName); f != "" {
		base = strings.TrimSuffix(filepath.Base(f), filepath.Ext(f))
	}
	name = fmt.Sprintf("%s.log", base)
	return
}
