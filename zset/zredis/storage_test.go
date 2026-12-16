package zredis

import (
	"context"
	"errors"
	"math"
	"reflect"
	"strconv"
	"testing"

	"github.com/alicebob/miniredis/v2"
	"github.com/go-redis/redis/v8"
	"github.com/hwcer/cosgo/zset"
)

func testClient(t *testing.T) *redis.Client {
	t.Helper()
	srv := miniredis.RunT(t)
	client := redis.NewClient(&redis.Options{Addr: srv.Addr()})
	t.Cleanup(func() { client.Close() })
	return client
}

func TestFullStorage(t *testing.T) {
	client := testClient(t)
	store := New[float64](client, "full", -1)
	opts := []zset.Option{zset.WithMaxSize(3), zset.WithReserveSize(0), zset.WithFullStorage(), zset.WithStorage(store)}
	z, err := zset.New[float64](opts...)
	if err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 103; i++ {
		if _, err = z.ZAdd(float64(i)+0.25, strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if _, ok := z.ZScore("0"); ok {
		t.Fatal("懒淘汰后仍在内存")
	}
	if s, ok, err := store.Get("0"); err != nil || !ok || s != 0 {
		t.Fatal(s, ok, err)
	}
	if s, err := z.ZAdd(1.5, "low"); err != nil || s != 1 {
		t.Fatal(s, err)
	}
	if s, err := z.ZIncr(0.25, "low"); err != nil || s != 1 {
		t.Fatal(s, err)
	}
	if _, ok := z.ZScore("low"); ok {
		t.Fatal("守门员未拦截低分")
	}
	if n, err := client.ZCard(context.Background(), "full").Result(); err != nil || n != 104 {
		t.Fatal(n, err)
	}
	z, err = zset.New[float64](opts...)
	if err != nil {
		t.Fatal(err)
	}
	if key, s := z.ZElement(2); key != "100" || s != 100 {
		t.Fatal(key, s)
	}
	if _, ok := z.ZScore("low"); ok {
		t.Fatal("全量加载未限制内存")
	}
	if s, err := z.ZIncr(103, "low"); err != nil || s != 104 {
		t.Fatal(s, err)
	}
	if key, s := z.ZElement(0); key != "low" || s != 104 {
		t.Fatal(key, s)
	}
	if ok, err := z.ZRem("0"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if n, err := z.ZRemRangeByRank(0, 0); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	for _, key := range []string{"low", "0"} {
		if _, ok, err := store.Get(key); err != nil || ok {
			t.Fatal(key, ok, err)
		}
	}
	if n, err := client.ZCard(context.Background(), "full").Result(); err != nil || n != 102 {
		t.Fatal(n, err)
	}
}

func TestRedisMutationAndReload(t *testing.T) {
	client := testClient(t)
	ctx := context.Background()
	opts := []zset.Option{zset.WithMaxSize(3), zset.WithReserveSize(1), zset.WithStorage(New[float64](client, "scores", -1))}
	z, err := zset.New[float64](opts...)
	if err != nil {
		t.Fatal(err)
	}
	for i := -1; i < 103; i++ {
		if _, err = z.ZAdd(float64(i)+0.25, strconv.Itoa(i)); err != nil {
			t.Fatal(err)
		}
	}
	if n, err := client.ZCard(ctx, "scores").Result(); err != nil || n != 4 {
		t.Fatal(n, err)
	}
	if _, err := z.ZIncr(0.5, "102"); !errors.Is(err, zset.ErrFullStorageRequired) {
		t.Fatal(err)
	}
	if _, err = z.ZAdd(0.01, "low"); err != nil {
		t.Fatal(err)
	}
	if n, err := client.ZCard(ctx, "scores").Result(); err != nil || n != 4 {
		t.Fatal(n, err)
	}
	if _, err = z.ZAdd(105.5, "new"); err != nil {
		t.Fatal(err)
	}
	restored, err := zset.New[float64](opts...)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(restored.ZRange(0, -1), z.ZRange(0, -1)) {
		t.Fatal(restored.ZRange(0, -1))
	}
	if s, ok := restored.ZScore("100"); !ok || s != 100 {
		t.Fatal(s, ok)
	}
	if ok, err := restored.ZRem("new"); err != nil || !ok {
		t.Fatal(err)
	}
	if n, err := restored.ZRemRangeByRank(-1, -1); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if n, err := restored.ZRemRangeByScore(101, 103); err != nil || n != 2 {
		t.Fatal(n, err)
	}
	if n, err := client.ZCard(ctx, "scores").Result(); err != nil || n != 0 {
		t.Fatal(n, err)
	}
}

func testPrecision[T zset.Number](t *testing.T, client *redis.Client, key string, value T) {
	t.Helper()
	store := New[T](client, key, -1)
	z, err := zset.New[T](zset.WithStorage(store))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = z.ZAdd(value, "member"); err != nil {
		t.Fatal(err)
	}
	z, err = zset.New[T](zset.WithStorage(store))
	if err != nil {
		t.Fatal(err)
	}
	if s, ok := z.ZScore("member"); !ok || s != value {
		t.Fatal(s, ok)
	}
}

func TestRedisPrecision(t *testing.T) {
	type points uint64
	client := testClient(t)
	testPrecision(t, client, "max", int64(1<<53))
	testPrecision(t, client, "min", int64(math.MinInt64))
	testPrecision(t, client, "unsigned", points(1<<63))
	testPrecision(t, client, "small", float32(1234567))
	testPrecision(t, client, "large", math.MaxFloat64)
	if _, err := zset.New[int8](zset.WithStorage(New[int8](client, "max", -1))); err == nil {
		t.Fatal("加载越界分数")
	}
}

func TestRedisPagedLoad(t *testing.T) {
	client := testClient(t)
	rows := make([]zset.Entry[uint16], 1025)
	for i := range rows {
		rows[i] = zset.Entry[uint16]{Key: strconv.Itoa(i), Score: uint16(i)}
	}
	store := New[uint16](client, "pages", -1)
	if err := store.SetAndDelete(rows); err != nil {
		t.Fatal(err)
	}
	for _, limit := range []int64{0, 1024, 1025} {
		count := 0
		err := store.Load(limit, -1, func(key string, score uint16) error {
			if key != strconv.Itoa(1024-count) || int(score) != 1024-count {
				t.Fatal(count, key, score)
			}
			count++
			return nil
		})
		if err != nil || (limit == 0 && count != 1025) || (limit != 0 && int64(count) != limit) {
			t.Fatal(limit, count, err)
		}
	}
	store = New[uint16](client, "asc-pages", 1)
	if err := store.SetAndDelete(rows); err != nil {
		t.Fatal(err)
	}
	z, err := zset.New[uint16](zset.WithStorage(store), zset.WithFullStorage(), zset.WithOrder(1), zset.WithMaxSize(5))
	if err != nil {
		t.Fatal(err)
	}
	if z.ZCard() != 5 {
		t.Fatal(z.ZCard())
	}
	if k, s := z.ZElement(4); k != "4" || s != 4 {
		t.Fatal(k, s)
	}
	if n, err := client.ZCard(context.Background(), "pages").Result(); n != 1025 || err != nil {
		t.Fatal(n, err)
	}
}

func TestRedisLoadTiesBeforeLimit(t *testing.T) {
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		store := New[int64](client, "ties"+strconv.Itoa(int(order)), order)
		for _, key := range []string{"z", "f", "d", "e", "a", "b", "c"} {
			if err := store.Set(key, 100); err != nil {
				t.Fatal(err)
			}
		}
		if err := store.Set("high", 101); err != nil {
			t.Fatal(err)
		}
		if err := store.Set("low", 99); err != nil {
			t.Fatal(err)
		}
		first, last := "high", "low"
		if order > 0 {
			first, last = last, first
		}
		for _, tt := range []struct {
			limit int64
			want  string
		}{
			{4, first + "zfd"}, {0, first + "zfdeabc" + last}, {1, first},
		} {
			var keys string
			err := store.Load(tt.limit, order, func(key string, s int64) error {
				if key != "low" && key != "high" && s != 100 {
					t.Fatal(key, s)
				}
				keys += key
				return nil
			})
			if err != nil || keys != tt.want {
				t.Fatal(keys, tt.want, err)
			}
		}
		stop := errors.New("stop")
		calls := 0
		if err := store.Load(3, order, func(string, int64) error { calls++; return stop }); !errors.Is(err, stop) || calls != 1 {
			t.Fatal(calls, err)
		}
	}
}

func TestRedisStartupOrderAndLiveFIFO(t *testing.T) {
	store := New[int64](testClient(t), "restart", -1)
	opts := []zset.Option{zset.WithMaxSize(1), zset.WithReserveSize(1), zset.WithStorage(store), zset.WithFullStorage()}
	z, err := zset.New[int64](opts...)
	if err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"a", "m", "z"} {
		if _, err = z.ZAdd(7, key); err != nil {
			t.Fatal(err)
		}
	}
	if key, _ := z.ZElement(0); key != "a" {
		t.Fatal(key)
	}
	z, err = zset.New[int64](opts...)
	if err != nil {
		t.Fatal(err)
	}
	if key, _ := z.ZElement(0); key != "a" {
		t.Fatal(key)
	}
	if _, ok := z.ZScore("z"); ok {
		t.Fatal("同分边界超出加载数量")
	}
	if _, err = z.ZRem("a"); err != nil {
		t.Fatal(err)
	}
	if key, _ := z.ZElement(0); key != "m" {
		t.Fatal(key)
	}
}

func TestRedisRejectLossyScores(t *testing.T) {
	client := testClient(t)
	ctx := context.Background()
	store := New[int64](client, "precise", -1)
	z, err := zset.New[int64](zset.WithStorage(store), zset.WithFullStorage())
	if err != nil {
		t.Fatal(err)
	}
	if _, err = z.ZAdd(1<<53, "a"); err != nil {
		t.Fatal(err)
	}
	if typ := client.Type(ctx, "precise").Val(); typ != "zset" {
		t.Fatal(typ)
	}
	if _, err = z.ZIncr(1, "a"); err == nil {
		t.Fatal("不应静默舍入增量结果")
	}
	if _, err = z.ZAdd(math.MaxInt64, "a"); err == nil {
		t.Fatal("不应静默舍入最大整数")
	}
	if err = New[uint64](client, "precise", -1).Set("u", math.MaxUint64); err == nil {
		t.Fatal("无符号整数精度丢失")
	}
	if err = store.SetAndDelete([]zset.Entry[int64]{{Key: "b", Score: 2}, {Key: "bad", Score: -(1 << 53) - 1}}, "a"); err == nil {
		t.Fatal("应在事务前拒绝整个批次")
	}
	if score, ok := z.ZScore("a"); !ok || score != 1<<53 {
		t.Fatal(score, ok)
	}
	if score, ok, err := store.Get("a"); err != nil || !ok || score != 1<<53 {
		t.Fatal(score, ok, err)
	}
	if count := client.ZCard(ctx, "precise").Val(); count != 1 {
		t.Fatal(count)
	}
}

func TestRedisLimitedLoadAndWrongType(t *testing.T) {
	client := testClient(t)
	ctx := context.Background()
	store := New[float64](client, "limited", -1)
	if err := store.Set("top", 10); err != nil {
		t.Fatal(err)
	}
	if err := client.ZAdd(ctx, "limited", &redis.Z{Member: "fraction", Score: 1.25}).Err(); err != nil {
		t.Fatal(err)
	}

	z, err := zset.New[float64](zset.WithStorage(store), zset.WithMaxSize(1), zset.WithReserveSize(0))
	if err != nil || z.ZCard() != 1 {
		t.Fatal(err)
	}
	if _, _, err = store.Get("fraction"); err == nil {
		t.Fatal("整数存储应拒绝小数")
	}
	if _, err = zset.New[float64](zset.WithStorage(store)); err == nil {
		t.Fatal("不限量加载应检查全部分数")
	}
	if err = client.HSet(ctx, "legacy", "a", "42").Err(); err != nil {
		t.Fatal(err)
	}
	if _, err = zset.New[int64](zset.WithStorage(New[int64](client, "legacy", -1))); err == nil {
		t.Fatal("旧 Hash 不应当作空榜")
	}
	if raw := client.HGet(ctx, "legacy", "a").Val(); raw != "42" {
		t.Fatal(raw)
	}
}
