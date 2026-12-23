package cosgo

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
)

const (
	AppName                     string = "name"
	AppPprof                    string = "pprof"
	AppDebug                    string = "debug"
	AppMaintain                 string = "maintain"      //维护开关,所有 cosgo 进程共用同一份配置
	AppBinDir                   string = "bin"           //程序目录
	AppWorkerDir                string = "dir"           //工作目录
	AppConfigNamePidFile        string = "pid"           //pid file dir
	AppConfigNameLogsPath       string = "logs.path"     //logs dir
	AppConfigNameLogsLevel      string = "logs.level"    //logs level
	AppConfigNameConfigFileExt  string = "ConfigFileExt" //config file default ext name,只能在程序中设置
	AppConfigNameConfigFileName string = "config"        //config file

)

func init() {
	Config.Flags(AppName, "", "", "app name")
	Config.Flags(AppPprof, "", "", "pprof server address")
	Config.Flags(AppDebug, "", false, "developer model")
	Config.Flags(AppWorkerDir, "", "", "working directory")
	Config.Flags(AppConfigNamePidFile, "", "", "pid file")
	Config.Flags(AppConfigNameConfigFileName, "c", "", "use config file")
	Config.SetDefault(AppConfigNameConfigFileExt, "toml")

	workDir, _ := os.Getwd()
	appBinFile, _ := exec.LookPath(os.Args[0])
	appDir, appName := filepath.Split(appBinFile)

	if filepath.IsAbs(appBinFile) {
		appDir = filepath.Dir(appDir)
		workDir = filepath.Dir(appDir)
	} else {
		appDir = filepath.Join(workDir, filepath.Dir(appBinFile))
		workDir, _ = filepath.Split(appDir)
		workDir = filepath.Dir(workDir)
	}

	if ext := filepath.Ext(appName); ext != "" {
		appName = strings.TrimSuffix(appName, ext)
	}
	Config.SetDefault(AppName, appName)

	Config.SetDefault(AppBinDir, appDir)
	Config.SetDefault(AppWorkerDir, workDir)
}
