package zset

import (
	"errors"
	"fmt"
)

// ErrAtomicStorageRequired 表示普通限容量榜的存储缺少原子替换能力。
var ErrAtomicStorageRequired = errors.New("zset: bounded partial storage requires atomic SetAndDelete")

// Entry 记录一个待持久化成员。批量递补时按内存排名依次写入，保留同分顺序。
type Entry[T Number] struct {
	Key   string
	Score T
}

// Storage 每个集合由一个实例负责写入。
// Load 按 order 指定的分数方向和存储自定的同分规则排序，再取前 limit 名。
// limit 为 0 表示不限制。依次调用 yield，遇到错误立即返回。
type Storage[T Number] interface {
	Load(limit int64, order int8, yield func(key string, score T) error) error
	Get(key string) (score T, ok bool, err error)
	Set(key string, score T) error
	Delete(keys ...string) error
}

// AtomicStorage 供普通限容量榜使用。递补和淘汰必须一起生效，失败时不得部分写入。
type AtomicStorage[T Number] interface {
	Storage[T]
	SetAndDelete(set []Entry[T], remove ...string) error
}

// restore 依次插入，保留存储返回的同分顺序。加载过程不回写。
func (this *ZSet[T]) restore(key string, score T) error {
	score, err := this.checkedScore(score)
	if err != nil {
		return fmt.Errorf("invalid score for key %q: %w", key, err)
	}
	if _, ok := this.dict[key]; ok {
		return fmt.Errorf("duplicate key %q", key)
	}
	if this.capacity > 0 && this.zsl.length >= this.capacity {
		return fmt.Errorf("storage returned more than %d members", this.capacity)
	}
	if tail := this.zsl.tail; tail != nil && this.zsl.precedesScore(score, tail.score) {
		return fmt.Errorf("storage returned out-of-order score for key %q", key)
	}
	this.dict[key] = this.zsl.zslInsert(score, key)
	return nil
}

// 持久化模式串行化写操作，存储 I/O 期间允许读者访问上一次已提交的内存状态。
func (this *ZSet[T]) beginWrite() {
	if this.storage != nil {
		this.writer.Lock()
	}
	this.lock.Lock()
}

func (this *ZSet[T]) endWrite() {
	this.lock.Unlock()
	if this.storage != nil {
		this.writer.Unlock()
	}
}

// 普通存储只保留榜内及候补。懒淘汰仅延迟清理内存，避免重启时遗漏待删除的键。
func (this *ZSet[T]) persist(key string, score, old T, oldRank int64) error {
	this.lock.Unlock()
	defer this.lock.Lock()
	if this.full || this.guard.Load() == nil {
		return this.storage.Set(key, score)
	}
	// 暂留内存的成员可能在删除其他成员时递补，改分时就要确保可持久化。
	if oldRank >= 0 && this.zsl.length > this.capacity {
		if validator, ok := this.storage.(interface{ ValidateScore(T) error }); ok {
			if err := validator.ValidateScore(score); err != nil {
				return fmt.Errorf("zset: member %q: %w", key, err)
			}
		}
	}
	if oldRank < 0 || oldRank >= this.capacity {
		// 从候补范围外进入，替换原守门员。
		if !this.canEnter(score) {
			return nil
		}
		last := this.zsl.zslElement(this.capacity - 1)
		return this.batch.SetAndDelete([]Entry[T]{{Key: key, Score: score}}, last.id)
	}
	// 已缓存成员降分，与首位待淘汰成员同分时，由更早到达该分数的成员递补。
	if this.zsl.length > this.capacity && this.zsl.precedesScore(old, score) {
		next := this.zsl.zslElement(this.capacity)
		if !this.zsl.precedesScore(score, next.score) {
			return this.batch.SetAndDelete([]Entry[T]{{Key: next.id, Score: next.score}}, key)
		}
	}
	return this.storage.Set(key, score)
}

func (this *ZSet[T]) removeKeys(keys []string) error {
	this.lock.Unlock()
	defer this.lock.Lock()
	if this.full || this.capacity == 0 || this.zsl.length <= this.capacity {
		return this.storage.Delete(keys...)
	}
	var promoted []Entry[T]
	for n := this.zsl.zslElement(this.capacity); n != nil && len(promoted) < len(keys); n = n.level[0].forward {
		promoted = append(promoted, Entry[T]{Key: n.id, Score: n.score})
	}
	return this.batch.SetAndDelete(promoted, keys...)
}

func (this *ZSet[T]) lookup(key string) (T, bool, error) {
	this.lock.Unlock()
	defer this.lock.Lock()
	score, ok, err := this.storage.Get(key)
	if err != nil || !ok {
		return 0, false, err
	}
	score, err = this.checkedScore(score)
	return score, err == nil, err
}

// rangeKeys 删除前校验整个区间，只有存储需要按键删除时才分配切片。
func (this *ZSet[T]) rangeKeys(start, end int64, collect bool) ([]string, error) {
	if int64(len(this.dict)) != this.zsl.length {
		return nil, ErrIndexMismatch
	}
	var keys []string
	if collect {
		keys = make([]string, 0, end-start+1)
	}
	for n := this.zsl.zslElement(start); start <= end; n = n.level[0].forward {
		if n == nil || this.dict[n.id] != n {
			return nil, ErrIndexMismatch
		}
		if collect {
			keys = append(keys, n.id)
		}
		start++
	}
	return keys, nil
}
