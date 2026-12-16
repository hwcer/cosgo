package zredis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"testing"

	"github.com/go-redis/redis/v8"
	"github.com/hwcer/cosgo/zset"
)

func TestPartialStorageRejectsLossyScoreBeforePromotion(t *testing.T) {
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		store := New[int64](client, fmt.Sprintf("promotion:%d", order), order)
		z, err := zset.New[int64](zset.WithStorage(store), zset.WithMaxSize(1), zset.WithReserveSize(0))
		if err != nil {
			t.Fatal(err)
		}
		first, second := -20*int64(order), -10*int64(order)
		if _, err = z.ZAdd(second, "a"); err != nil {
			t.Fatal(err)
		}
		if _, err = z.ZAdd(first, "b"); err != nil {
			t.Fatal(err)
		}
		// 分别覆盖暂留成员改分和榜内成员降至候补范围外。
		for _, key := range []string{"a", "b"} {
			if _, err = z.ZAdd(int64(order)*(1<<53+1), key); err == nil {
				t.Fatalf("order=%d: accepted lossy score for %q", order, key)
			}
			if s, ok := z.ZScore("a"); !ok || s != second {
				t.Fatal(s, ok)
			}
			if k, s := z.ZElement(0); k != "b" || s != first {
				t.Fatal(k, s)
			}
			if s, ok, err := store.Get("b"); err != nil || !ok || s != first {
				t.Fatal(s, ok, err)
			}
			if _, ok, err := store.Get("a"); err != nil || ok {
				t.Fatal(ok, err)
			}
		}
		if ok, err := z.ZRem("b"); err != nil || !ok {
			t.Fatal(ok, err)
		}
		if s, ok, err := store.Get("a"); err != nil || !ok || s != second {
			t.Fatal(s, ok, err)
		}
	}
}

func TestIntegerBusinessIncrement(t *testing.T) {
	client := testClient(t)
	type points float32
	store := New[points](client, "precision", -1, WithTiebreak())
	z, err := zset.New[points](zset.WithStorage(store), zset.WithFullStorage())
	if err != nil {
		t.Fatal(err)
	}
	if s, err := z.ZAdd(100.75, "a"); err != nil || s != 100 {
		t.Fatal(s, err)
	}
	for _, delta := range []points{0.25, -0.25} {
		if s, err := z.ZIncr(delta, "a"); err != nil || s != 100 {
			t.Fatal(s, err)
		}
	}
	if _, err = z.ZAdd(1<<24, "a"); err != nil {
		t.Fatal(err)
	}
	if _, err = z.ZIncr(1, "a"); !errors.Is(err, zset.ErrScorePrecision) {
		t.Fatal(err)
	}
	if s, ok, err := store.Get("a"); err != nil || !ok || s != 1<<24 {
		t.Fatal(s, ok, err)
	}
	if s, _ := z.ZScore("a"); s != 1<<24 {
		t.Fatal(s)
	}
	if s, err := z.ZIncr(2.9, "a"); err != nil || s != 1<<24+2 {
		t.Fatal(s, err)
	}
}

func TestForcedFloatReload(t *testing.T) {
	client := testClient(t)
	ctx := context.Background()
	for _, order := range []int8{-1, 1} {
		for i, base := range []float64{-100, 0, 100, 1e14, 1 << 53, 1e30, -1e30, math.MaxFloat64} {
			key := fmt.Sprintf("float-reload:%d:%d", order, i)
			store := New[float64](client, key, order, WithTiebreak())
			for _, member := range []string{"m", "z", "a"} {
				if err := store.Set(member, base+math.Copysign(0.75, base)); err != nil {
					t.Fatal(key, err)
				}
			}
			z, err := zset.New[float64](zset.WithStorage(New[float64](client, key, order, WithTiebreak())))
			if err != nil {
				t.Fatal(key, err)
			}
			if z.ZCount(base, base) != 3 {
				t.Fatal(key, z.ZRange(0, -1))
			}
			for j, member := range []string{"m", "z", "a"} {
				raw, err := client.ZScore(ctx, key, member).Result()
				if err != nil || math.Trunc(raw) != base {
					t.Fatal(key, member, raw, err)
				}
				if s, ok, err := store.Get(member); err != nil || !ok || s != base {
					t.Fatal(key, member, s, err)
				}
				if k, _ := z.ZElement(int64(j)); math.Abs(base) < 1<<52 && k != member {
					t.Fatal(key, j, k)
				}
			}
		}
	}
}

func TestFloatAcrossInt64(t *testing.T) {
	client := testClient(t)
	for _, opts := range [][]Option{nil, {WithTiebreak()}} {
		key := fmt.Sprint("overflow:", len(opts))
		store := New[float64](client, key, -1, opts...)
		z, err := zset.New[float64](zset.WithStorage(store), zset.WithFullStorage(), zset.WithMaxSize(1), zset.WithReserveSize(0))
		if err != nil {
			t.Fatal(err)
		}
		if _, err = z.ZAdd(1<<62, "a"); err != nil {
			t.Fatal(err)
		}
		if _, err = z.ZAdd(1<<64, "b"); err != nil {
			t.Fatal(err)
		}
		if v, err := z.ZIncr(1<<62, "a"); err != nil || v != 1<<63 {
			t.Fatal(v, err)
		}
		if v, err := z.ZIncr(1<<65, "a"); err != nil || v != 5*0x1p63 {
			t.Fatal(v, err)
		}
		if _, err = z.ZIncr(1, "a"); !errors.Is(err, zset.ErrScorePrecision) {
			t.Fatal(err)
		}
		restored, err := zset.New[float64](zset.WithStorage(New[float64](client, key, -1, opts...)))
		if err != nil {
			t.Fatal(err)
		}
		if k, s := restored.ZElement(0); k != "a" || s != 5*0x1p63 {
			t.Fatal(k, s)
		}
	}
}

func TestExhaustedTiesKeepInteger(t *testing.T) {
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		for _, base := range []int64{1<<51 + 1, -(1 << 51) - 1} {
			key := fmt.Sprintf("precision:%d:%d", order, base)
			store := New[int64](client, key, order)
			entries := []zset.Entry[int64]{{Key: "upper", Score: base + 1}, {Key: "lower", Score: base - 1}}
			for i := 0; i < 8; i++ {
				entries = append(entries, zset.Entry[int64]{Key: fmt.Sprint(i), Score: base})
			}
			if err := store.SetAndDelete(entries); err != nil {
				t.Fatal(err)
			}
			if err := store.Set("extra", base); err != nil {
				t.Fatal(err)
			}
			restored, err := zset.New[int64](zset.WithStorage(New[int64](client, key, order)))
			if err != nil {
				t.Fatal(err)
			}
			if restored.ZCount(base, base) != 9 || restored.ZCard() != 11 {
				t.Fatal(restored.ZRange(0, -1))
			}
			if _, s := restored.ZElement(0); s != base-int64(order) {
				t.Fatal(s)
			}
			if _, s := restored.ZElement(10); s != base+int64(order) {
				t.Fatal(s)
			}
		}
	}
}

func TestRedisFormatMismatch(t *testing.T) {
	client := testClient(t)
	ctx := context.Background()
	plain := New[float64](client, "plain", -1)
	if err := plain.Set("a", 100.75); err != nil {
		t.Fatal(err)
	}
	forced := New[float64](client, "plain", -1, WithTiebreak())
	for _, wrong := range []*Storage[float64]{forced, New[float64](client, "plain", 1)} {
		if z, err := zset.New[float64](zset.WithStorage(wrong)); !errors.Is(err, ErrStorageFormat) || z != nil {
			t.Fatal(z, err)
		}
		if err := wrong.Set("a", 8); !errors.Is(err, ErrStorageFormat) {
			t.Fatal(err)
		}
		if err := wrong.Delete("a"); !errors.Is(err, ErrStorageFormat) {
			t.Fatal(err)
		}
		if _, _, err := wrong.Get("a"); !errors.Is(err, ErrStorageFormat) {
			t.Fatal(err)
		}
	}
	if s, ok, err := plain.Get("a"); err != nil || !ok || s != 100 {
		t.Fatal(s, err)
	}
	if err := client.ZAdd(ctx, "old", &redis.Z{Member: "a", Score: 100.75}).Err(); err != nil {
		t.Fatal(err)
	}
	old := New[float64](client, "old", -1, WithTiebreak())
	if _, err := zset.New[float64](zset.WithStorage(old)); !errors.Is(err, ErrStorageFormat) {
		t.Fatal(err)
	}
	if err := old.Set("a", 200); !errors.Is(err, ErrStorageFormat) {
		t.Fatal(err)
	}
	if raw := client.ZScore(ctx, "old", "a").Val(); raw != 100.75 {
		t.Fatal(raw)
	}
	if client.Exists(ctx, "old:zredis:format").Val() != 0 {
		t.Fatal("不能给旧榜自动添加格式标记")
	}
}

func TestLookupAndUpdateWithTiedScores(t *testing.T) {
	client := testClient(t)
	for _, order := range []int8{-1, 1} {
		for _, base := range []float64{-100, 0, 100, 1e14, 1e30} {
			key := fmt.Sprintf("lookup:%d:%v", order, base)
			store := New[float64](client, key, order, WithTiebreak())
			for _, member := range []string{"a", "b", "c"} {
				if err := store.Set(member, base); err != nil {
					t.Fatal(err)
				}
			}
			// 直接使用 Redis 中含排序偏移的分数作为查询边界。
			raw, err := client.ZScore(context.Background(), key, "b").Result()
			if err != nil || math.Trunc(raw) != base {
				t.Fatal(raw, err)
			}
			if math.Abs(base) < 1e15 && raw == base {
				t.Fatal("未生成同分偏移", raw)
			}
			open := func() *zset.ZSet[float64] {
				z, err := zset.New[float64](zset.WithStorage(New[float64](client, key, order, WithTiebreak())), zset.WithFullStorage())
				if err != nil {
					t.Fatal(err)
				}
				return z
			}
			z := open()
			if n := z.ZCount(raw, raw); n != 3 {
				t.Fatal(raw, n)
			}
			seen := map[string]bool{}
			z.ZRangeByScoreWithCallback(raw, raw, func(score float64, member string) {
				if score != base {
					t.Fatal(score)
				}
				seen[member] = true
			})
			if !seen["a"] || !seen["b"] || !seen["c"] {
				t.Fatal(seen)
			}
			rank, _ := z.ZRank("b")
			if s, err := z.ZAdd(raw, "b"); err != nil || s != base {
				t.Fatal(s, err)
			}
			if got, _ := z.ZRank("b"); got != rank {
				t.Fatal(rank, got)
			}
			next := base + 1
			if base == 1e30 {
				next = 2e30
			}
			if s, err := z.ZAdd(next, "b"); err != nil || s != next {
				t.Fatal(s, err)
			}
			if score, ok, err := store.Get("b"); err != nil || !ok || score != next {
				t.Fatal(score, ok, err)
			}
			if ok, err := z.ZRem("a"); err != nil || !ok {
				t.Fatal(ok, err)
			}
			z = open()
			if n := z.ZCount(raw, raw); n != 1 {
				t.Fatal(raw, n)
			}
			if s, ok := z.ZScore("c"); !ok || s != base {
				t.Fatal(s, ok)
			}
			if n, err := z.ZRemRangeByScore(raw, raw); err != nil || n != 1 {
				t.Fatal(raw, n, err)
			}
			z = open()
			if k, s := z.ZElement(0); k != "b" || s != next || z.ZCard() != 1 {
				t.Fatal(z.ZRange(0, -1))
			}
		}
	}
}

func TestIncrementUncachedTiedMember(t *testing.T) {
	client := testClient(t)
	store := New[float64](client, "uncached", -1, WithTiebreak())
	for _, key := range []string{"first", "second", "third"} {
		if err := store.Set(key, 100); err != nil {
			t.Fatal(err)
		}
	}
	z, err := zset.New[float64](zset.WithStorage(store), zset.WithFullStorage(), zset.WithMaxSize(1), zset.WithReserveSize(0))
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := z.ZScore("second"); ok {
		t.Fatal("第二名应只存在于 Redis")
	}
	if score, err := z.ZIncr(1.75, "second"); err != nil || score != 101 {
		t.Fatal(score, err)
	}
	if key, score := z.ZElement(0); key != "second" || score != 101 {
		t.Fatal(key, score)
	}
	for _, key := range []string{"first", "third"} {
		if score, ok, err := store.Get(key); err != nil || !ok || score != 100 {
			t.Fatal(key, score, ok, err)
		}
	}
}
