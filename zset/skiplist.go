/*
 * Copyright (c) 2009-2012, Salvatore Sanfilippo <antirez at gmail dot com>
 * Copyright (c) 2009-2012, Pieter Noordhuis <pcnoordhuis at gmail dot com>
 * All rights reserved.
 *
 * Redistribution and use in source and binary forms, with or without
 * modification, are permitted provided that the following conditions are met:
 *
 *   * Redistributions of source code must retain the above copyright notice,
 *     this list of conditions and the following disclaimer.
 *   * Redistributions in binary form must reproduce the above copyright
 *     notice, this list of conditions and the following disclaimer in the
 *     documentation and/or other materials provided with the distribution.
 *   * Neither the name of Redis nor the names of its contributors may be used
 *     to endorse or promote products derived from this software without
 *     specific prior written permission.
 *
 * THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS "AS IS"
 * AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT LIMITED TO, THE
 * IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR A PARTICULAR PURPOSE
 * ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT OWNER OR CONTRIBUTORS BE
 * LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL, SPECIAL, EXEMPLARY, OR
 * CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT LIMITED TO, PROCUREMENT OF
 * SUBSTITUTE GOODS OR SERVICES; LOSS OF USE, DATA, OR PROFITS; OR BUSINESS
 * INTERRUPTION) HOWEVER CAUSED AND ON ANY THEORY OF LIABILITY, WHETHER IN
 * CONTRACT, STRICT LIABILITY, OR TORT (INCLUDING NEGLIGENCE OR OTHERWISE)
 * ARISING IN ANY WAY OUT OF THE USE OF THIS SOFTWARE, EVEN IF ADVISED OF THE
 * POSSIBILITY OF SUCH DAMAGE.
 */

// 跳表（Skip List）实现
//
// 跳表是一种概率性数据结构，通过多层链表实现 O(log N) 的增删查改。
// 本实现支持降序（order < 0）和升序（order > 0）两种排列方式。
//
// 同分时按到达该分数的序号升序排列。序号只在当前跳表中有效，加载时按返回顺序重建。

package zset

import (
	"math"
	"math/rand"
	"reflect"
)

// zSkipListMaxLevel 跳表最大层数，32 层可支撑约 42 亿个元素
const zSkipListMaxLevel = 32

// zLevel 跳表节点在某一层的索引信息
type zLevel[T Number] struct {
	forward *zNode[T] // 同层下一个节点的指针
	span    int64     // 到 forward 节点的距离（跨越的节点数），用于计算排名
}

// zNode 跳表节点
type zNode[T Number] struct {
	id       string      // 元素唯一标识（key）
	score    T           // 元素分数，决定排序位置
	sequence uint64      // 同分时先到先排，升降序共用
	backward *zNode[T]   // 第 0 层的前驱节点指针，用于反向遍历
	level    []zLevel[T] // 各层索引（值类型切片），level[0] 是最底层
}

// zNodeCombo 将节点和固定长度的层数组放在同一块内存中。
type zNodeCombo[T Number, Levels any] struct {
	node   zNode[T]
	levels Levels
}

// skipList 跳表
type skipList[T Number] struct {
	header       *zNode[T]  // 头节点（哨兵节点，不存储实际数据）
	tail         *zNode[T]  // 尾节点指针，指向最后一个实际节点
	length       int64      // 当前节点总数（不含 header）
	lastSequence uint64     // 本次建榜以来最近分配的序号
	level        int16      // 当前最高层数（从 1 开始）
	order        int8       // 排序方向：< 0 降序（高分在前），> 0 升序（低分在前）
	floating     bool       // 浮点分数按整数部分定位，整数分数直接比较原值
	rng          *rand.Rand // 私有随机源，避免全局 rand 争用
}

// zslCreateNode 约 94% 的节点只有一两层，按层数内联，避免统一预留四层。
func zslCreateNode[T Number](level int16, score T, id string) *zNode[T] {
	var node *zNode[T]
	switch level {
	case 1:
		c := new(zNodeCombo[T, [1]zLevel[T]])
		node = &c.node
		node.level = c.levels[:]
	case 2:
		c := new(zNodeCombo[T, [2]zLevel[T]])
		node = &c.node
		node.level = c.levels[:]
	case 3, 4:
		c := new(zNodeCombo[T, [4]zLevel[T]])
		node = &c.node
		node.level = c.levels[:level]
	default:
		node = &zNode[T]{level: make([]zLevel[T], level)}
	}
	node.score = score
	node.id = id
	return node
}

// zslCreate 创建并初始化一个空跳表
func zslCreate[T Number](order int8) *skipList[T] {
	kind := reflect.TypeOf(T(0)).Kind()
	this := &skipList[T]{
		floating: kind == reflect.Float32 || kind == reflect.Float64,
		level:    1,
		// header 层数为 zSkipListMaxLevel，走 make 分支（仅此一个节点）
		header: zslCreateNode[T](zSkipListMaxLevel, 0, ""),
		rng:    rand.New(rand.NewSource(rand.Int63())),
	}
	// 各层末端没有后继时，span 表示到表尾还剩多少个节点，空表为 0。
	this.order = order
	return this
}

// randomLevel 随机生成节点层数
// 使用私有随机源的单次 Uint64 调用，每 2 bit 决定一层（25% 概率提升）
func (this *skipList[T]) randomLevel() int16 {
	bits := this.rng.Uint64()
	level := int16(1)
	for level < zSkipListMaxLevel && bits&3 == 0 {
		level++
		bits >>= 2
	}
	return level
}

// integerPart 浮点分数向零取整，不转 int64，保留超出 int64 范围的数量级。
// 整数分数不经过 float64，避免合并超过 2^53 的相邻整数。
func (this *skipList[T]) integerPart(score T) T {
	if this.floating {
		return T(math.Trunc(float64(score)))
	}
	return score
}

// precedesScore 判断 score1 是否在排序中严格排在 score2 前面
func (this *skipList[T]) precedesScore(score1, score2 T) bool {
	if this.order < 0 {
		return score1 > score2
	}
	return score1 < score2
}

// precedesOrEqualScore 判断 score1 是否排在 score2 前面或与之相等
// 用于 insert：遍历时跳过所有同分节点，保证 FIFO
func (this *skipList[T]) precedesOrEqualScore(score1, score2 T) bool {
	if this.order < 0 {
		return score1 >= score2
	}
	return score1 <= score2
}

// rangeEntryScore 返回按分数范围查询时的入口分数
// 降序从 max 进入，升序从 min 进入
func (this *skipList[T]) rangeEntryScore(min, max T) T {
	if this.order < 0 {
		return max
	}
	return min
}

// rangeExitScore 返回按分数范围查询时的出口分数
// 降序到 min 结束，升序到 max 结束
func (this *skipList[T]) rangeExitScore(min, max T) T {
	if this.order < 0 {
		return min
	}
	return max
}

// nextSequence 在写锁内或初始化时调用。耗尽时按现有排名重新编号，保持同分次序。
func (this *skipList[T]) nextSequence() uint64 {
	if this.lastSequence == math.MaxUint64 {
		this.lastSequence = 0
		for n := this.header.level[0].forward; n != nil; n = n.level[0].forward {
			this.lastSequence++
			n.sequence = this.lastSequence
		}
	}
	this.lastSequence++
	return this.lastSequence
}

// zslInsert 新节点的序号必然最大，直接跳过同分组即可插到组尾。
func (this *skipList[T]) zslInsert(score T, id string) *zNode[T] {
	node := zslCreateNode(this.randomLevel(), score, id)
	this.link(node)
	return node
}

// link 新增和改分重排共用。摘下的节点沿用原层数，各层指针和跨度全部重写。
func (this *skipList[T]) link(node *zNode[T]) {
	var update [zSkipListMaxLevel]*zNode[T]
	var rank [zSkipListMaxLevel]int64

	x := this.header
	for i := this.level - 1; i >= 0; i-- {
		if i == this.level-1 {
			rank[i] = 0
		} else {
			rank[i] = rank[i+1]
		}
		for x.level[i].forward != nil &&
			this.precedesOrEqualScore(x.level[i].forward.score, node.score) {
			rank[i] += x.level[i].span
			x = x.level[i].forward
		}
		update[i] = x
	}

	level := int16(len(node.level))
	if level > this.level {
		for i := this.level; i < level; i++ {
			rank[i] = 0
			update[i] = this.header
			update[i].level[i].span = this.length
		}
		this.level = level
	}

	x = node
	x.sequence = this.nextSequence()
	for i := int16(0); i < level; i++ {
		x.level[i].forward = update[i].level[i].forward
		update[i].level[i].forward = x
		x.level[i].span = update[i].level[i].span - (rank[0] - rank[i])
		update[i].level[i].span = (rank[0] - rank[i]) + 1
	}
	for i := level; i < this.level; i++ {
		update[i].level[i].span++
	}

	if update[0] == this.header {
		x.backward = nil
	} else {
		x.backward = update[0]
	}
	if x.level[0].forward != nil {
		x.level[0].forward.backward = x
	} else {
		this.tail = x
	}

	this.length++
}

// zslDeleteNode 从跳表中摘除节点 x，接收数组指针以保持栈分配
func (this *skipList[T]) zslDeleteNode(x *zNode[T], update *[zSkipListMaxLevel]*zNode[T]) {
	for i := int16(0); i < this.level; i++ {
		if update[i].level[i].forward == x {
			update[i].level[i].span += x.level[i].span - 1
			update[i].level[i].forward = x.level[i].forward
		} else {
			update[i].level[i].span--
		}
	}
	if x.level[0].forward != nil {
		x.level[0].forward.backward = x.backward
	} else {
		this.tail = x.backward
	}
	for this.level > 1 && this.header.level[this.level-1].forward == nil {
		this.level--
	}
	this.length--
}

// linked 核对第 0 层前驱，拒绝字典中已摘除或同键的其他节点。
func (this *skipList[T]) linked(node *zNode[T]) bool {
	if len(node.level) == 0 {
		return false
	}
	prev := node.backward
	if prev == nil {
		prev = this.header
	}
	return len(prev.level) > 0 && prev.level[0].forward == node
}

// rankFromNode 从节点出发，每次取最高层的跨度。最后一跳直接计入到表尾的剩余距离。
// 使用完整长度计算从 0 开始的排名，候补和暂留成员由调用方过滤。
func (this *skipList[T]) rankFromNode(node *zNode[T]) int64 {
	rank := this.length - 1
	for node != nil {
		edge := node.level[len(node.level)-1]
		rank -= edge.span
		node = edge.forward
	}
	return rank
}

// canStay 改分后必须排在所有同分成员之后。前驱可以同分，后继只能严格落后。
func (this *skipList[T]) canStay(node *zNode[T], score T) bool {
	prev, next := node.backward, node.level[0].forward
	return (prev == nil || this.precedesOrEqualScore(prev.score, score)) &&
		(next == nil || this.precedesScore(score, next.score))
}

// locate 按整数分和序号逐层定位，收集摘除节点所需的各层前驱。
func (this *skipList[T]) locate(target *zNode[T], update *[zSkipListMaxLevel]*zNode[T]) int64 {
	var rank int64
	score := this.integerPart(target.score)
	x := this.header
	for i := this.level - 1; i >= 0; i-- {
		for next := x.level[i].forward; next != nil; next = x.level[i].forward {
			if next == target {
				break // 写操作继续下探，补齐低层前驱
			}
			part := this.integerPart(next.score)
			if part == score {
				if next.sequence >= target.sequence {
					break
				}
			} else if !this.precedesScore(part, score) {
				break
			}
			rank += x.level[i].span
			x = next
		}
		update[i] = x
	}
	if x.level[0].forward != target {
		return -1
	}
	return rank
}

// zslElement 获取指定 0-based 排名的节点，O(log n)
func (this *skipList[T]) zslElement(rank int64) *zNode[T] {
	target := rank + 1
	var traversed int64
	x := this.header

	for i := this.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil && (traversed+x.level[i].span) <= target {
			traversed += x.level[i].span
			x = x.level[i].forward
		}
		if traversed == target {
			return x
		}
	}
	return nil
}

// zslFirstInRange 返回分数范围 [min, max] 内第一个元素的 0-based 排名
// 不存在时返回 -1。O(log n)
func (this *skipList[T]) zslFirstInRange(min, max T) int64 {
	entry := this.rangeEntryScore(min, max)
	var rank int64
	x := this.header
	for i := this.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil && this.precedesScore(x.level[i].forward.score, entry) {
			rank += x.level[i].span
			x = x.level[i].forward
		}
	}
	x = x.level[0].forward
	if x == nil || x.score < min || x.score > max {
		return -1
	}
	return rank
}

// zslLastInRange 返回分数范围 [min, max] 内最后一个元素的 0-based 排名
// 不存在时返回 -1。O(log n)
func (this *skipList[T]) zslLastInRange(min, max T) int64 {
	exit := this.rangeExitScore(min, max)
	var rank int64
	x := this.header
	for i := this.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil && this.precedesOrEqualScore(x.level[i].forward.score, exit) {
			rank += x.level[i].span
			x = x.level[i].forward
		}
	}
	if x == this.header || x.score < min || x.score > max {
		return -1
	}
	return rank - 1
}

// zslRange 返回排名在 [start, end]（0-based）范围内的节点列表，O(log n + k)
func (this *skipList[T]) zslRange(start, end int64) []ZNode[T] {
	if start > end {
		return nil
	}

	span := (end - start) + 1
	result := make([]ZNode[T], 0, span)

	x := this.header
	var traversed int64
	for i := this.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil && (traversed+x.level[i].span) <= start {
			traversed += x.level[i].span
			x = x.level[i].forward
		}
	}

	x = x.level[0].forward
	currentRank := start

	for x != nil && span > 0 {
		result = append(result, ZNode[T]{
			Score: x.score,
			Key:   x.id,
			Rank:  currentRank,
		})
		x = x.level[0].forward
		currentRank++
		span--
	}

	return result
}

// zslDeleteRangeByRank 删除排名在 [start, end]（0-based）范围内的所有节点
func (this *skipList[T]) zslDeleteRangeByRank(start, end int64, dict map[string]*zNode[T]) int64 {
	var update [zSkipListMaxLevel]*zNode[T]
	var traversed, removed int64
	x := this.header

	for i := this.level - 1; i >= 0; i-- {
		for x.level[i].forward != nil && (traversed+x.level[i].span) <= start {
			traversed += x.level[i].span
			x = x.level[i].forward
		}
		update[i] = x
	}

	x = x.level[0].forward
	for x != nil && traversed <= end {
		next := x.level[0].forward
		this.zslDeleteNode(x, &update)
		delete(dict, x.id)
		removed++
		traversed++
		x = next
	}
	return removed
}
