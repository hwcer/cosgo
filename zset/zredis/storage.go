// Package zredis 使用 Redis 有序集合持久化 zset 的成员和分数。
package zredis

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"sync"
	"sync/atomic"

	"github.com/go-redis/redis/v8"
	"github.com/hwcer/cosgo/zset"
)

// Option 配置 Redis 存储。
type Option func(*options)

type options struct {
	tiebreak bool
}

// WithTiebreak 为浮点榜启用同分先到先得。整数榜默认启用。
func WithTiebreak() Option {
	return func(o *options) { o.tiebreak = true }
}

// Storage 使用一个 ZSET 保存业务分数和可选的同分偏移。
type Storage[T zset.Number] struct {
	client   redis.Cmdable
	key      string
	order    int8
	tiebreak bool
	floating bool
	writer   sync.Mutex
	format   string
	verified atomic.Bool
}

// New 创建 Redis 存储。order 负数降序，正数升序，集合默认沿用此方向。
func New[T zset.Number](client redis.Cmdable, key string, order int8, opts ...Option) *Storage[T] {
	var o options
	for _, opt := range opts {
		opt(&o)
	}
	kind := reflect.TypeOf(T(0)).Kind()
	floating := kind == reflect.Float32 || kind == reflect.Float64
	tie := !floating || o.tiebreak
	return &Storage[T]{
		client:   client,
		key:      key,
		order:    order,
		format:   fmt.Sprintf("v1:%s:%d:%t:%t", kind, reflect.TypeOf(T(0)).Bits(), order < 0, tie),
		tiebreak: tie,
		floating: floating,
	}
}

// Order 返回写入同分顺序和加载时使用的排序方向。
func (this *Storage[T]) Order() int8 { return this.order }

// ValidateScore 检查业务分数能否无损往返 Redis，供暂留内存的成员在改分时预检。
func (this *Storage[T]) ValidateScore(score T) error {
	raw := float64(score)
	if this.floating {
		raw = math.Trunc(raw)
		score = T(raw)
	}
	decoded, err := this.exact(raw)
	if err != nil || decoded != score {
		return fmt.Errorf("zredis: score %v is not exactly representable as a Redis score", score)
	}
	return nil
}

func (this *Storage[T]) encode(key string, score T) (*redis.Z, error) {
	if this.order == 0 {
		return nil, errors.New("zredis: order must be nonzero")
	}
	if err := this.ValidateScore(score); err != nil {
		return nil, fmt.Errorf("zredis: member %q: %w", key, err)
	}
	return &redis.Z{Member: key, Score: math.Trunc(float64(score))}, nil
}

func (this *Storage[T]) exact(raw float64) (T, error) {
	score := T(raw)
	if !math.IsInf(raw, 0) && math.Trunc(raw) == raw && float64(score) == raw {
		// 某些架构的越界转换会饱和到最大整数，该整数转回浮点后仍可能等于上界。
		if raw >= 1<<63 {
			switch reflect.TypeOf(score).Kind() {
			case reflect.Int, reflect.Int64:
				return 0, fmt.Errorf("zredis: score %v overflows %T", raw, score)
			case reflect.Uint, reflect.Uint64, reflect.Uintptr:
				if raw >= 1<<64 {
					return 0, fmt.Errorf("zredis: score %v overflows %T", raw, score)
				}
			}
		}
		return score, nil
	}
	return 0, fmt.Errorf("zredis: score %v is not exactly representable as %T", raw, score)
}

// Load 按 Redis 原生顺序分页读取，limit 为 0 时读取全部。
// 启用同分排序时先剥离小数偏移，再转换为 T。
func (this *Storage[T]) Load(limit int64, order int8, yield func(string, T) error) error {
	if limit < 0 || order == 0 || this.order == 0 || (order < 0) != (this.order < 0) {
		return errors.New("zredis: invalid limit or conflicting order")
	}
	if err := this.checkFormat(false); err != nil {
		return err
	}
	read := this.client.ZRangeWithScores
	if this.order < 0 {
		read = this.client.ZRevRangeWithScores
	}
	ctx := context.Background()
	const pageSize = 1024
	for start := int64(0); limit == 0 || start < limit; start += pageSize {
		stop := start + pageSize - 1
		if limit > 0 && stop >= limit {
			stop = limit - 1
		}
		rows, err := read(ctx, this.key, start, stop).Result()
		if err != nil {
			return err
		}
		for _, row := range rows {
			key, ok := row.Member.(string)
			if !ok {
				return fmt.Errorf("zredis: unexpected member type %T", row.Member)
			}
			score, err := this.decode(row.Score)
			if err != nil {
				return fmt.Errorf("member %q: %w", key, err)
			}
			if err = yield(key, score); err != nil {
				return err
			}
		}
		if len(rows) < pageSize {
			break
		}
	}
	return nil
}

// Get 供全量模式读取未缓存的成员。
func (this *Storage[T]) Get(key string) (T, bool, error) {
	if err := this.checkFormat(false); err != nil {
		return 0, false, err
	}
	ctx := context.Background()
	raw, err := this.client.ZScore(ctx, this.key, key).Result()
	if err == redis.Nil {
		return 0, false, nil
	}
	if err != nil {
		return 0, false, err
	}
	score, err := this.decode(raw)
	return score, err == nil, err
}

// Set 保存成员的最终分数。
func (this *Storage[T]) Set(key string, score T) error {
	node, err := this.encode(key, score)
	if err != nil {
		return err
	}
	return this.write([]*redis.Z{node}, nil)
}

// Delete 按成员键批量删除。
func (this *Storage[T]) Delete(keys ...string) error {
	if len(keys) == 0 {
		return nil
	}
	return this.write(nil, keys)
}

// SetAndDelete 在事务前校验全部分数，再一起保存递补成员并删除被替换的成员。
func (this *Storage[T]) SetAndDelete(set []zset.Entry[T], keys ...string) error {
	if len(set) == 0 {
		return this.Delete(keys...)
	}
	seen := make(map[string]bool, len(set)+len(keys))
	for _, key := range keys {
		seen[key] = true
	}
	nodes := make([]*redis.Z, 0, len(set))
	for _, entry := range set {
		if seen[entry.Key] {
			return fmt.Errorf("zredis: conflicting operations for %q", entry.Key)
		}
		seen[entry.Key] = true
		node, err := this.encode(entry.Key, entry.Score)
		if err != nil {
			return err
		}
		nodes = append(nodes, node)
	}
	return this.write(nodes, keys)
}

func (this *Storage[T]) write(nodes []*redis.Z, keys []string) error {
	this.writer.Lock()
	defer this.writer.Unlock()
	if err := this.checkFormat(len(nodes) > 0); err != nil {
		return err
	}
	ctx := context.Background()
	if this.tiebreak && len(nodes) > 0 {
		var err error
		nodes, err = this.assignTies(ctx, nodes, keys)
		if err != nil {
			return err
		}
		if len(nodes) == 0 && len(keys) == 0 {
			return nil
		}
	}
	if len(nodes) == 0 {
		return this.client.ZRem(ctx, this.key, keys).Err()
	}
	if len(keys) == 0 {
		return this.client.ZAdd(ctx, this.key, nodes...).Err()
	}
	_, err := this.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.ZAdd(ctx, this.key, nodes...)
		pipe.ZRem(ctx, this.key, keys)
		return nil
	})
	return err
}
