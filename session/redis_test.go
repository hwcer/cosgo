package session

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/alicebob/miniredis/v2"
	goredis "github.com/go-redis/redis/v8"
	"github.com/hwcer/cosgo"
	"github.com/hwcer/cosgo/redis"
	"github.com/hwcer/cosgo/scc"
)

func TestRedisShutdownOwnership(t *testing.T) {
	// 子进程隔离 cosgo 启停对全局事件、日志和 SCC 的影响。
	if os.Getenv("COSGO_TEST_SESSION_REDIS") == "" {
		cmd := exec.Command(os.Args[0], "-test.run=^TestRedisShutdownOwnership$", "-test.timeout=10s")
		cmd.Env = append(os.Environ(), "COSGO_TEST_SESSION_REDIS=1")
		cmd.Dir = t.TempDir()
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("Redis 关机测试失败 %v\n%s", err, out)
		}
		return
	}
	os.Args = os.Args[:1]
	cosgo.Config.Set(cosgo.AppConfigNameLogsPath, "")

	addr := miniredis.RunT(t).Addr()
	owned, err := NewRedis(addr)
	if err != nil {
		t.Fatal(err)
	}
	client, err := redis.New(addr)
	if err != nil {
		t.Fatal(err)
	}
	defer client.Close()
	if _, err := NewRedis(client); err != nil {
		t.Fatal(err)
	}

	cosgo.Start(false)
	if _, err := NewRedis(addr); err == nil {
		t.Fatal("启动完成后不应再通过地址创建 Redis 客户端")
	}
	if _, err := NewRedis(client); err != nil {
		t.Fatalf("启动完成后仍应允许传入已有客户端: %v", err)
	}
	scc.CGO(func(ctx context.Context) {
		<-ctx.Done()
		if err := owned.client.Ping(t.Context()).Err(); err != nil {
			t.Errorf("后台任务退出前 Redis 客户端应继续可用: %v", err)
		}
	})
	if !cosgo.Close() {
		t.Fatal("关机请求未受理")
	}
	cosgo.WaitForSystemExit()
	if err := owned.client.Ping(t.Context()).Err(); !errors.Is(err, goredis.ErrClosed) {
		t.Fatalf("内部创建的 Redis 客户端应已关闭，得到 %v", err)
	}
	if err := client.Ping(t.Context()).Err(); err != nil {
		t.Fatalf("外部传入的 Redis 客户端应继续可用: %v", err)
	}
}
