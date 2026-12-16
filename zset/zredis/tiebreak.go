package zredis

import (
	"context"
	"fmt"
	"math"
	"strconv"

	"github.com/go-redis/redis/v8"
)

// decode 在 float64 上先还原整数，不能先转成低精度的 T 或把大分数转成 int64。
func (this *Storage[T]) decode(raw float64) (T, error) {
	if !this.tiebreak {
		return this.exact(raw)
	}
	base := math.Trunc(raw)
	if math.Abs(raw-base) > 0.5 {
		return 0, fmt.Errorf("%w: invalid tie score %v", ErrStorageFormat, raw)
	}
	return this.exact(base)
}

// window 偏移只朝远离零的方向扩展，确保直接向零取整也能得到原分。
// 半分若已被舍入到相邻整数或还原后不一致，就停用该分数的偏移。
func (this *Storage[T]) window(base float64) (first, last float64) {
	outer := base + 0.5
	if base < 0 {
		outer = base - 0.5
	}
	if math.Trunc(outer) != base {
		outer = base
	}
	if (this.order < 0) == (base >= 0) {
		return outer, base
	}
	return base, outer
}

func (this *Storage[T]) rangeFor(base float64, count int64) *redis.ZRangeBy {
	low, high := this.window(base)
	if low > high {
		low, high = high, low
	}
	return &redis.ZRangeBy{Min: strconv.FormatFloat(low, 'f', -1, 64), Max: strconv.FormatFloat(high, 'f', -1, 64), Count: count}
}

// assignTies 对无法附加偏移的大分数直接使用原值。其余分数批量读取原分和同分组末位。
func (this *Storage[T]) assignTies(ctx context.Context, nodes []*redis.Z, remove []string) ([]*redis.Z, error) {
	if len(nodes) == 1 {
		if first, last := this.window(nodes[0].Score); first == last {
			return nodes, nil
		}
	}
	current := make([]*redis.FloatCmd, len(nodes))
	tails := make(map[float64]*redis.ZSliceCmd)
	_, err := this.client.Pipelined(ctx, func(pipe redis.Pipeliner) error {
		read := pipe.ZRevRangeByScoreWithScores
		if this.order < 0 {
			read = pipe.ZRangeByScoreWithScores
		}
		for i, node := range nodes {
			if first, last := this.window(node.Score); first == last {
				continue
			}
			current[i] = pipe.ZScore(ctx, this.key, node.Member.(string))
			if tails[node.Score] == nil {
				tails[node.Score] = read(ctx, this.key, this.rangeFor(node.Score, 1))
			}
		}
		return nil
	})
	if err != nil && err != redis.Nil {
		return nil, err
	}
	result := make([]*redis.Z, 0, len(nodes))
	pending := make(map[float64][]*redis.Z, len(tails))
	for i, node := range nodes {
		if current[i] == nil {
			result = append(result, node)
			continue
		}
		raw, err := current[i].Result()
		if err == nil {
			old, err := this.decode(raw)
			if err != nil {
				return nil, err
			}
			if float64(old) == node.Score {
				continue
			}
		} else if err != redis.Nil {
			return nil, err
		}
		pending[node.Score] = append(pending[node.Score], node)
	}
	for base, group := range pending {
		rows, err := tails[base].Result()
		if err != nil {
			return nil, err
		}
		if !this.allocate(base, group, rows) && len(rows) > 0 {
			group, err = this.compact(ctx, base, group, nodes, remove)
			if err != nil {
				return nil, err
			}
		}
		result = append(result, group...)
	}
	return result, nil
}

// allocate 按到达顺序分配，返回是否每个成员都获得了独立位置。
func (this *Storage[T]) allocate(base float64, group []*redis.Z, tail []redis.Z) bool {
	first, end := this.window(base)
	if len(tail) == 0 && len(group) == 1 {
		group[0].Score = base
		return true
	}
	last := first
	if len(tail) > 0 {
		last = tail[0].Score
	}
	distinct := true
	for i, node := range group {
		if i > 0 || len(tail) > 0 {
			next := math.Nextafter(last, end)
			if last == 0 && end != 0 {
				next = math.Copysign(0.25, end)
			}
			if next == last {
				distinct = false
			}
			last = next
		}
		node.Score = last
	}
	return distinct
}

// compact 只在同分组末端耗尽时回收空位。限制重排规模，超出时保留已分配的末位。
// 旧成员保持 Redis 返回顺序，递补者按内存顺序追加，最后一次性写回。
func (this *Storage[T]) compact(ctx context.Context, base float64, group, changed []*redis.Z, remove []string) ([]*redis.Z, error) {
	const maxRepack = 1024
	read := this.client.ZRangeByScoreWithScores
	if this.order < 0 {
		read = this.client.ZRevRangeByScoreWithScores
	}
	rows, err := read(ctx, this.key, this.rangeFor(base, maxRepack+1)).Result()
	if err != nil {
		return nil, err
	}
	if len(rows) > maxRepack {
		return group, nil
	}
	skip := make(map[string]bool, len(remove))
	for _, key := range remove {
		skip[key] = true
	}
	for _, node := range changed {
		value, err := this.decode(node.Score)
		if err != nil {
			return nil, err
		}
		if float64(value) != base {
			skip[node.Member.(string)] = true
		}
	}
	packed := make([]*redis.Z, 0, len(rows)+len(group))
	for i := range rows {
		if !skip[rows[i].Member.(string)] {
			row := rows[i]
			packed = append(packed, &row)
		}
	}
	retained := len(packed)
	packed = append(packed, group...)
	this.allocate(base, packed, nil)
	// 位置已紧凑时只提交新成员，避免同分越多、重复写入越多。
	updated := packed[:0]
	i := 0
	for _, row := range rows {
		if skip[row.Member.(string)] {
			continue
		}
		if row.Score != packed[i].Score {
			updated = append(updated, packed[i])
		}
		i++
	}
	return append(updated, packed[retained:]...), nil
}
