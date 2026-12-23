package cosgo

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/hwcer/cosgo/phase"
	"github.com/spf13/viper"
)

// 本文件钉「热更重读 toml + 顶层 maintain → phase」的三个口径:
// ① load 重读文件,新值生效(Init/Reload 共用同一条路径);
// ② IsSet 守卫——配置里从没写过 maintain 的进程,load 不碰 phase,
//    运行期置位(gomcp / master 推送)不会被一次 reload 悄悄清掉;
// ③ 配置文件解析失败,Reload 报错(reload 序列据此中止热更)。

func writeConfig(t *testing.T, content string) string {
	t.Helper()
	f := filepath.Join(t.TempDir(), "reload_test.toml")
	if err := os.WriteFile(f, []byte(content), 0644); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestConfigLoadApplyMaintain(t *testing.T) {
	old := Config.GetString(AppConfigNameConfigFileName)
	t.Cleanup(func() {
		Config.Set(AppConfigNameConfigFileName, old)
		phase.Maintain(false)
	})
	f := writeConfig(t, "maintain = false\n")
	Config.Set(AppConfigNameConfigFileName, f)
	if err := Config.load(); err != nil {
		t.Fatal(err)
	}
	if phase.Maintain() {
		t.Fatal("maintain=false 应落到 phase")
	}
	//改文件重读:热更路径拿新值
	f2 := writeConfig(t, "maintain = true\n")
	Config.Set(AppConfigNameConfigFileName, f2)
	if err := Config.Reload(); err != nil {
		t.Fatal(err)
	}
	if !phase.Maintain() {
		t.Fatal("maintain=true 热更后应落到 phase")
	}
}

func TestConfigLoadMaintainIsSetGuard(t *testing.T) {
	phase.Maintain(true) //模拟 gomcp / master 推送的运行期置位
	t.Cleanup(func() { phase.Maintain(false) })
	//独立实例:配置里没有 maintain 键
	f := writeConfig(t, "debug = false\n")
	c := &config{Viper: viper.New()}
	c.SetConfigFile(f)
	if err := c.load(); err != nil {
		t.Fatal(err)
	}
	if !phase.Maintain() {
		t.Fatal("配置未写 maintain 时 load 不得清运行期置位(IsSet 守卫)")
	}
}

func TestConfigReloadParseError(t *testing.T) {
	old := Config.GetString(AppConfigNameConfigFileName)
	t.Cleanup(func() { Config.Set(AppConfigNameConfigFileName, old) })
	f := writeConfig(t, "maintain = ][ 不合法\n")
	Config.Set(AppConfigNameConfigFileName, f)
	if err := Config.Reload(); err == nil {
		t.Fatal("配置文件解析失败应报错,由 reload 序列中止热更")
	}
}
