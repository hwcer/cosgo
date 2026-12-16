package zredis

import (
	"context"

	"fmt"
	"reflect"
	"testing"

	"github.com/hwcer/cosgo/zset"
)

func TestInstanceOrder(t *testing.T) {
	client := testClient(t)
	store := New[int64](client, "asc", 1)
	for _, options := range [][]zset.Option{
		{zset.WithOrder(-1), zset.WithStorage(store)},
		{zset.WithStorage(store), zset.WithOrder(-1)},
		{zset.WithStorage(New[int64](client, "invalid", 0))},
	} {
		if _, err := zset.New[int64](options...); err == nil {
			t.Fatal("排序方向无效或冲突时必须报错")
		}
	}
	if err := store.Load(1, -1, func(string, int64) error { return nil }); err == nil {
		t.Fatal("读取方向与写入方向冲突")
	}
	z, err := zset.New[int64](zset.WithStorage(store))
	if err != nil {
		t.Fatal(err)
	}
	if _, err = z.ZAdd(3, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err = z.ZAdd(1, "b"); err != nil {
		t.Fatal(err)
	}
	if k, _ := z.ZElement(0); k != "b" {
		t.Fatal("集合没有沿用 Redis 的升序配置")
	}
}

func TestIntegerTieRestartAndIncrement(t *testing.T) {
	type points int64
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		for _, base := range []points{-100, -1, 0, 1, 100, 1 << 40} {
			key := fmt.Sprintf("scores:%d:%d", order, base)
			open := func() *zset.ZSet[points] {
				z, err := zset.New[points](zset.WithStorage(New[points](client, key, order)), zset.WithFullStorage())
				if err != nil {
					t.Fatal(err)
				}
				return z
			}
			z := open()
			for _, member := range []string{"m", "a", "z"} {
				if score, err := z.ZAdd(base, member); err != nil || score != base {
					t.Fatal(key, member, score, err)
				}
			}
			// 直接通过适配器重复保存，不能让已有成员排到末尾。
			store := New[points](client, key, order)
			if err := store.Set("a", base); err != nil {
				t.Fatal(err)
			}
			if s, ok, err := store.Get("a"); err != nil || !ok || s != base {
				t.Fatal(s, ok, err)
			}
			z = open()
			if _, err := z.ZAdd(base, "n"); err != nil {
				t.Fatal(err)
			}
			if score, err := z.ZIncr(1, "a"); err != nil || score != base+1 {
				t.Fatal(score, err)
			}
			if score, err := z.ZIncr(-1, "a"); err != nil || score != base {
				t.Fatal(score, err)
			}
			z = open()
			for i, want := range []string{"m", "z", "n", "a"} {
				if got, s := z.ZElement(int64(i)); got != want || s != base {
					t.Fatalf("%s 第 %d 名得到 %s %d，期望 %s %d", key, i, got, s, want, base)
				}
			}
		}
	}
}

func TestIntegerBatchPromotion(t *testing.T) {
	type points uint32
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		key := fmt.Sprintf("batch:%d", order)
		opts := []zset.Option{zset.WithStorage(New[points](client, key, order)), zset.WithMaxSize(4), zset.WithReserveSize(0)}
		z, err := zset.New[points](opts...)
		if err != nil {
			t.Fatal(err)
		}
		for _, member := range []string{"m", "c", "b", "a"} {
			if _, err = z.ZAdd(10, member); err != nil {
				t.Fatal(err)
			}
		}
		for _, member := range []string{"x", "y", "z"} {
			if _, err = z.ZAdd(points(10-int(order)), member); err != nil {
				t.Fatal(err)
			}
		}
		if n, err := z.ZRemRangeByRank(0, 2); err != nil || n != 3 {
			t.Fatal(n, err)
		}
		restored, err := zset.New[points](opts...)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(restored.ZRange(0, -1), z.ZRange(0, -1)) {
			t.Fatal(restored.ZRange(0, -1), z.ZRange(0, -1))
		}
	}
}

func TestFloatingDefaultOrder(t *testing.T) {
	type points float32
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		key := fmt.Sprintf("float:%d", order)
		store := New[points](client, key, order)
		for _, member := range []string{"m", "a", "z"} {
			if err := store.Set(member, 1.25); err != nil {
				t.Fatal(err)
			}
			raw, err := client.ZScore(context.Background(), key, member).Result()
			if err != nil || raw != 1 {
				t.Fatal(raw, err)
			}
		}
		z, err := zset.New[points](zset.WithStorage(store))
		if err != nil {
			t.Fatal(err)
		}
		k, _ := z.ZElement(0)
		if (order < 0 && k != "z") || (order > 0 && k != "a") {
			t.Fatal(k)
		}
	}
}

func TestLargeTieChurn(t *testing.T) {
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		for _, score := range []int64{1e14, 1 << 53} {
			key := fmt.Sprintf("churn:%d:%d", order, score)
			store := New[int64](client, key, order)
			z, err := zset.New[int64](zset.WithStorage(store))
			if err != nil {
				t.Fatal(err)
			}
			for i := 0; i < 80; i++ {
				if _, err = z.ZAdd(score, fmt.Sprint(i)); err != nil {
					t.Fatal(i, err)
				}
				if i > 0 {
					if ok, err := z.ZRem(fmt.Sprint(i - 1)); !ok || err != nil {
						t.Fatal(ok, err)
					}
				}
			}
			if _, err = z.ZAdd(score, "extra"); err != nil {
				t.Fatal(err)
			}
			restored, err := zset.New[int64](zset.WithStorage(New[int64](client, key, order)))
			if err != nil {
				t.Fatal(err)
			}
			if score == 1e14 && !reflect.DeepEqual(z.ZRange(0, -1), restored.ZRange(0, -1)) {
				t.Fatal("回收位置后应保持先后顺序")
			}
			if restored.ZCount(score, score) != 2 {
				t.Fatal("同分不能改变整数分数")
			}
			if n := client.ZCard(context.Background(), key).Val(); n != 2 {
				t.Fatal(n)
			}
		}
	}
}
