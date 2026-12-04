package cosgo

import (
	"strings"
	"testing"
)

// 日志名跟随配置名：--config 指定（server_1.toml / server_1）→ server_1.log；
// 未指定 → 回落程序名 <appName>.log。多进程同机部署按配置分日志文件。
func TestLogsFileNameFormatter(t *testing.T) {
	old := Config.GetString(AppConfigNameConfigFileName)
	t.Cleanup(func() { Config.Set(AppConfigNameConfigFileName, old) })

	Config.Set(AppConfigNameConfigFileName, "")
	if name, _, _ := logsFileNameFormatter(); name != Name()+".log" {
		t.Errorf("未指定 --config: got %q, want %q", name, Name()+".log")
	}

	for _, cfg := range []string{"server_1.toml", "server_1"} {
		Config.Set(AppConfigNameConfigFileName, cfg)
		name, _, _ := logsFileNameFormatter()
		if name != "server_1.log" {
			t.Errorf("--config %q: got %q, want server_1.log", cfg, name)
		}
		if strings.ContainsAny(name, `/\`) {
			t.Errorf("--config %q: 日志名不应带路径分隔符, got %q", cfg, name)
		}
	}
}
