// Package zset 提供基于跳表和字典的并发有序集合，默认降序，同分先到先得。
package zset

import (
	"errors"
	"math"
	"sync"
	"sync/atomic"
)

const cleanupBufferSize = 100

// ErrFullStorageRequired 表示未开启全量存储，无法保证增量计算的基准分完整。
var ErrFullStorageRequired = errors.New("zset: ZIncr requires WithFullStorage")

// ErrScorePrecision 表示增量无法在目标分数类型中保留。
var ErrScorePrecision = errors.New("zset: insufficient score precision for increment")

// ErrIndexMismatch 表示成员索引与跳表不一致。停止本次写入，避免残留旧节点。
var ErrIndexMismatch = errors.New("zset: member index and skip list disagree")

// ZSet 支持可选的容量限制和持久化，通过 New 创建。
type ZSet[T Number] struct {
	dict     map[string]*zNode[T] // 成员键直接指向跳表节点，分数只存一份
	zsl      *skipList[T]
	maxSize  int64             // 对外可见人数
	capacity int64             // 可见人数加候补人数，0 表示不限
	guard    atomic.Pointer[T] // 独立的只读门槛快照，不能与可原地改分的节点共享地址
	writer   sync.Mutex        // 串行化写入，定位前驱、校验和存储 I/O 期间允许并发读
	lock     sync.RWMutex      // 读操作持有读锁，写操作仅在提交内存变更时持有写锁
	storage  Storage[T]
	batch    AtomicStorage[T]
	full     bool
}

// ZNode 范围查询结果，排名从 0 开始。
type ZNode[T Number] struct {
	Key   string
	Rank  int64
	Score T
}

// 预检、入榜和更新跳表都使用存储可以还原的分数。
func (this *ZSet[T]) checkedScore(score T) (T, error) {
	if this.zsl.floating && (math.IsNaN(float64(score)) || math.IsInf(float64(score), 0)) {
		return 0, errors.New("zset: non-finite score")
	}
	return this.zsl.integerPart(score), nil
}

// CanEnter 无锁预检新成员，实际写入时重新检查。全量持久化时不能用预检结果跳过写入。
func (this *ZSet[T]) CanEnter(score T) bool {
	score, err := this.checkedScore(score)
	return err == nil && this.canEnter(score)
}

func (this *ZSet[T]) canEnter(score T) bool {
	guard := this.guard.Load()
	return guard == nil || this.zsl.precedesScore(score, *guard)
}

// guardNode 仅在容量已满时调用。只有存在暂留成员时，守门员才位于表尾之前。
func (this *ZSet[T]) guardNode() *zNode[T] {
	if this.zsl.length == this.capacity {
		return this.zsl.tail
	}
	return this.zsl.zslElement(this.capacity - 1)
}

func (this *ZSet[T]) updateGuard() {
	if this.capacity == 0 {
		return
	}
	if this.zsl.length < this.capacity {
		this.guard.Store(nil)
		return
	}
	score := this.guardNode().score
	if current := this.guard.Load(); current == nil || *current != score {
		snapshot := new(T)
		*snapshot = score
		this.guard.Store(snapshot)
	}
}

// ZAdd 插入或更新成员，返回实际保存的分数。未启用全量存储且被守门员拒绝时返回 0 和 nil。
func (this *ZSet[T]) ZAdd(score T, key string) (T, error) {
	return this.upsert(score, key, false)
}

// ZIncr 仅在启用 WithFullStorage 后可用，未缓存的成员从存储读取原分。有容量限制时，零增量不创建成员。
func (this *ZSet[T]) ZIncr(delta T, key string) (T, error) {
	if !this.full {
		return 0, ErrFullStorageRequired
	}
	return this.upsert(delta, key, true)
}

// add 两个操作数已向零取整。在 int64 范围内检查整数和能否无损返回 T。
// 浮点榜跨过 int64 边界后仍用原浮点类型排序，避免越界转换。
func (this *ZSet[T]) add(old, delta T) (T, error) {
	sum := old + delta
	if !this.zsl.floating {
		if (delta > 0 && sum < old) || (delta < 0 && sum > old) {
			return 0, errors.New("zset: score overflow")
		}
		return sum, nil
	}
	a, b := float64(old), float64(delta)
	if a >= -0x1p63 && a < 0x1p63 && b >= -0x1p63 && b < 0x1p63 {
		x, y := int64(old), int64(delta)
		exact := x + y
		if !((y > 0 && exact < x) || (y < 0 && exact > x)) {
			sum = T(exact)
			if float64(sum) >= 0x1p63 || int64(sum) != exact {
				return 0, ErrScorePrecision
			}
			return sum, nil
		}
	}
	if delta != 0 && sum == old {
		return 0, ErrScorePrecision
	}
	return this.checkedScore(sum)
}

// memberForWrite 在修改存储前校验字典和跳表。writer 锁保证提交前没有其他写入。
func (this *ZSet[T]) memberForWrite(key string) (*zNode[T], error) {
	if int64(len(this.dict)) != this.zsl.length {
		return nil, ErrIndexMismatch
	}
	node, ok := this.dict[key]
	if !ok {
		return nil, nil
	}
	if node == nil || node.id != key || !this.zsl.linked(node) {
		return nil, ErrIndexMismatch
	}
	return node, nil
}

func (this *ZSet[T]) upsert(score T, key string, incr bool) (T, error) {
	score, err := this.checkedScore(score)
	if err != nil {
		return 0, err
	}
	this.writer.Lock()
	defer this.writer.Unlock()
	node, err := this.memberForWrite(key)
	if err != nil {
		return 0, err
	}
	exists := node != nil
	var old T
	if exists {
		old = node.score
	}
	if incr {
		if !exists {
			old, _, err = this.lookup(key)
			if err != nil {
				return 0, err
			}
		}
		if score == 0 && (exists || this.maxSize > 0) {
			return old, nil
		}
		score, err = this.add(old, score)
		if err != nil {
			return 0, err
		}
	}
	if exists && old == score {
		return old, nil
	}
	admitted := exists || this.canEnter(score)
	if !admitted && !this.full {
		return 0, nil
	}

	var update [zSkipListMaxLevel]*zNode[T]
	oldRank := int64(-1)
	stay := exists && this.zsl.canStay(node, score)
	if exists && !stay {
		oldRank = this.zsl.locate(node, &update)
		if oldRank < 0 {
			return 0, ErrIndexMismatch
		}
	}

	trim := !exists && this.capacity > 0 && this.zsl.length+1-this.capacity >= cleanupBufferSize
	if trim {
		// 新成员插入后，原守门员及其后的节点将被批量摘除。
		if _, err := this.rangeKeys(this.capacity-1, this.zsl.length-1, false); err != nil {
			return 0, err
		}
	}
	if this.storage != nil {
		if err := this.persist(key, score, node, oldRank); err != nil {
			return 0, err
		}
	}
	if !admitted {
		return score, nil
	}
	this.lock.Lock()
	defer this.lock.Unlock()
	if stay {
		node.score = score
		node.sequence = this.zsl.nextSequence()
		// 名次不变时只有原门槛同分组可能改变门槛。
		if current := this.guard.Load(); current != nil && *current == old {
			this.updateGuard()
		}
		return score, nil
	}
	if exists {
		this.zsl.zslDeleteNode(node, &update)
		node.score = score
		this.zsl.link(node)
	} else {
		this.dict[key] = this.zsl.zslInsert(score, key)
	}
	if trim {
		this.zsl.zslDeleteRangeByRank(this.capacity, this.zsl.length-1, this.dict)
	}
	this.updateGuard()
	return score, nil
}

// ZRem 删除指定成员，包括仍在等待懒淘汰的成员。
func (this *ZSet[T]) ZRem(key string) (bool, error) {
	this.writer.Lock()
	defer this.writer.Unlock()
	var update [zSkipListMaxLevel]*zNode[T]
	node, err := this.memberForWrite(key)
	if err != nil {
		return false, err
	}
	var rank int64
	if node == nil {
		if !this.full {
			return false, nil
		}
		if _, ok, err := this.lookup(key); err != nil || !ok {
			return false, err
		}
	} else {
		rank = this.zsl.locate(node, &update)
		if rank < 0 {
			return false, ErrIndexMismatch
		}
	}
	if this.storage != nil && (this.full || this.capacity == 0 || rank < this.capacity) {
		if err := this.removeKeys([]string{key}); err != nil {
			return false, err
		}
	}
	if node != nil {
		this.lock.Lock()
		defer this.lock.Unlock()
		this.zsl.zslDeleteNode(node, &update)
		delete(this.dict, key)
		this.updateGuard()
	}
	return true, nil
}

// ZRemRangeByRank 删除可见排名闭区间内的元素，支持负索引。
func (this *ZSet[T]) ZRemRangeByRank(start, end int64) (int64, error) {
	this.writer.Lock()
	defer this.writer.Unlock()
	return this.removeRange(this.rankRange(start, end))
}

// ZRemRangeByScore 删除可见成员中分数在闭区间内的元素。
func (this *ZSet[T]) ZRemRangeByScore(min, max T) (int64, error) {
	this.writer.Lock()
	defer this.writer.Unlock()
	return this.removeRange(this.scoreRange(min, max))
}

func (this *ZSet[T]) removeRange(start, end int64) (int64, error) {
	if start > end {
		return 0, nil
	}
	keys, err := this.rangeKeys(start, end, this.storage != nil)
	if err != nil {
		return 0, err
	}
	if this.storage != nil {
		if err := this.removeKeys(keys); err != nil {
			return 0, err
		}
	}
	this.lock.Lock()
	defer this.lock.Unlock()
	removed := this.zsl.zslDeleteRangeByRank(start, end, this.dict)
	this.updateGuard()
	return removed, nil
}

// ZRank 获取元素排名（0-based）和分数，不存在或未入榜返回 rank=-1
func (this *ZSet[T]) ZRank(key string) (rank int64, score T) {
	this.lock.RLock()
	defer this.lock.RUnlock()
	node := this.dict[key]
	if node == nil || node.id != key || !this.zsl.linked(node) {
		return -1, 0
	}
	rank = this.zsl.rankFromNode(node)
	if rank < 0 || (this.maxSize > 0 && rank >= this.maxSize) {
		return -1, 0
	}
	return rank, node.score
}

// ZScore 查内存分数，包括候补和等待淘汰的成员，不访问存储。
func (this *ZSet[T]) ZScore(key string) (score T, ok bool) {
	this.lock.RLock()
	defer this.lock.RUnlock()
	node := this.dict[key]
	if node == nil || node.id != key {
		return 0, false
	}
	return node.score, true
}

// ZElement 获取指定排名的元素
func (this *ZSet[T]) ZElement(rank int64) (key string, score T) {
	this.lock.RLock()
	defer this.lock.RUnlock()
	if rank < 0 || rank >= this.zcard() {
		return "", 0
	}
	n := this.zsl.zslElement(rank)
	if n == nil {
		return "", 0
	}
	return n.id, n.score
}

// ZRange 按排名闭区间获取元素，支持负索引。
func (this *ZSet[T]) ZRange(start, end int64) []ZNode[T] {
	this.lock.RLock()
	defer this.lock.RUnlock()
	return this.zsl.zslRange(this.rankRange(start, end))
}

func (this *ZSet[T]) rankRange(start, end int64) (int64, int64) {
	n := this.zcard()
	if start < 0 {
		start += n
		if start < 0 {
			start = 0
		}
	}
	if end < 0 {
		end += n
	}
	if end >= n {
		end = n - 1
	}
	return start, end
}

// ZRangeWithCallback 按排名遍历快照，回调可重入。
func (this *ZSet[T]) ZRangeWithCallback(start, end int64, f func(T, string)) {
	for _, n := range this.ZRange(start, end) {
		f(n.Score, n.Key)
	}
}

// ZRangeByScore 按分数闭区间获取元素。
func (this *ZSet[T]) ZRangeByScore(min, max T) []ZNode[T] {
	this.lock.RLock()
	defer this.lock.RUnlock()
	return this.zsl.zslRange(this.scoreRange(min, max))
}

// ZRangeByScoreWithCallback 按分数遍历快照，回调可重入。
func (this *ZSet[T]) ZRangeByScoreWithCallback(min, max T, f func(T, string)) {
	for _, n := range this.ZRangeByScore(min, max) {
		f(n.Score, n.Key)
	}
}

// scoreRange 按业务整数分定位区间，再按可见排名截断，防止计入或误删候补。
func (this *ZSet[T]) scoreRange(min, max T) (int64, int64) {
	// 与写入保持一致。保留正负无穷作为开放边界，整数类型不经过浮点转换。
	min = this.zsl.integerPart(min)
	max = this.zsl.integerPart(max)
	if !(min <= max) {
		return 0, -1
	}
	start := this.zsl.zslFirstInRange(min, max)
	if start < 0 || start >= this.zcard() {
		return 0, -1
	}
	end := this.zsl.zslLastInRange(min, max)
	if end >= this.zcard() {
		end = this.zcard() - 1
	}
	return start, end
}

// ZCount 统计分数闭区间内的可见成员数。
func (this *ZSet[T]) ZCount(min, max T) int64 {
	this.lock.RLock()
	defer this.lock.RUnlock()
	start, end := this.scoreRange(min, max)
	return end - start + 1
}

// ZCard 返回可见成员数。
func (this *ZSet[T]) ZCard() int64 {
	this.lock.RLock()
	defer this.lock.RUnlock()
	return this.zcard()
}

func (this *ZSet[T]) zcard() int64 {
	if this.maxSize > 0 && this.zsl.length > this.maxSize {
		return this.maxSize
	}
	return this.zsl.length
}
