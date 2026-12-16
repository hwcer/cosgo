package zset

import (
	"errors"
	"math"
	"math/rand"
	"reflect"
	"sort"
	"strconv"
	"sync"
	"testing"
	"time"
)

// mapStorage 仅用于测试和基准，读写由集合串行化。
type mapStorage[T Number] map[string]T

func (this mapStorage[T]) Load(limit int64, order int8, yield func(string, T) error) error {
	keys := make([]string, 0, len(this))
	for key := range this {
		keys = append(keys, key)
	}
	sort.Slice(keys, func(i, j int) bool {
		a, b := keys[i], keys[j]
		if this[a] == this[b] {
			return a < b
		}
		if order < 0 {
			return this[a] > this[b]
		}
		return this[a] < this[b]
	})
	for i, key := range keys {
		if limit > 0 && int64(i) >= limit {
			break
		}
		if err := yield(key, this[key]); err != nil {
			return err
		}
	}
	return nil
}

func (this mapStorage[T]) Set(key string, score T) error {
	this[key] = score
	return nil
}

func (this mapStorage[T]) Delete(keys ...string) error {
	for _, key := range keys {
		delete(this, key)
	}
	return nil
}

func (this mapStorage[T]) SetAndDelete(set []Entry[T], keys ...string) error {
	for _, entry := range set {
		this[entry.Key] = entry.Score
	}
	return this.Delete(keys...)
}

func (this mapStorage[T]) Get(key string) (T, bool, error) {
	score, ok := this[key]
	return score, ok, nil
}

func newIncrSet(t testing.TB, opts ...Option) *ZSet[int64] {
	t.Helper()
	return newTestSet(t, append(opts, WithStorage(mapStorage[int64]{}), WithFullStorage())...)
}

func TestZIncrRequiresFullStorage(t *testing.T) {
	for _, opts := range [][]Option{nil, {WithMaxSize(1)}, {WithStorage(mapStorage[int64]{})}, {WithStorage(mapStorage[int64]{}), WithMaxSize(1)}} {
		z := newTestSet(t, opts...)
		if _, err := z.ZAdd(3, "a"); err != nil {
			t.Fatal(err)
		}
		for _, key := range []string{"a", "b"} {
			for _, delta := range []int64{0, 1, -1} {
				if _, err := z.ZIncr(delta, key); !errors.Is(err, ErrFullStorageRequired) {
					t.Fatal(key, delta, err)
				}
			}
		}
		if s, _ := z.ZScore("a"); s != 3 || z.ZCard() != 1 {
			t.Fatal(s, z.ZCard())
		}
	}
}

type testStorage struct {
	loadErr error
	limit   int64
	order   int8
	set     func(string, int64) error
	remove  func(...string) error
	batch   func([]Entry[int64], ...string) error
}

func (this *testStorage) Load(limit int64, order int8, yield func(string, int64) error) error {
	this.limit, this.order = limit, order
	if err := yield("first", 7); err != nil {
		return err
	}
	if err := yield("second", 7); err != nil {
		return err
	}
	return this.loadErr
}

func (this *testStorage) Set(key string, score int64) error { return this.set(key, score) }
func (this *testStorage) Delete(keys ...string) error       { return this.remove(keys...) }
func (this *testStorage) SetAndDelete(set []Entry[int64], keys ...string) error {
	return this.batch(set, keys...)
}
func (this *testStorage) Get(string) (int64, bool, error) { return 0, false, nil }

func TestOptionsAndLoad(t *testing.T) {
	for _, opt := range []Option{WithOrder(0), WithMaxSize(-1), WithReserveSize(-1), WithFullStorage(), WithStorage(&testStorage{}), WithStorage[float32](nil), nil} {
		if z, err := New[float32](opt); err == nil || z != nil {
			t.Fatalf("无效参数应报错: %v", z)
		}
	}

	failure := errors.New("load failed")
	if z, err := New[int64](WithStorage(&testStorage{loadErr: failure})); !errors.Is(err, failure) || z != nil {
		t.Fatalf("不能返回部分加载的实例: %v %v", z, err)
	}
}

func TestLoadCapacityAndOrder(t *testing.T) {
	for _, tt := range []struct {
		opts  []Option
		limit int64
		order int8
	}{
		{[]Option{WithMaxSize(1000)}, 1010, -1},
		{[]Option{WithOrder(1), WithReserveSize(3), WithMaxSize(2), WithFullStorage()}, 5, 1},
		{[]Option{WithMaxSize(2), WithReserveSize(0)}, 2, -1},
		{[]Option{WithReserveSize(11)}, 0, -1},
		{[]Option{WithMaxSize(math.MaxInt32), WithReserveSize(math.MaxInt32)}, 2 * math.MaxInt32, -1},
	} {
		store := &testStorage{}
		z := newTestSet(t, append(tt.opts, WithStorage(store))...)
		if store.limit != tt.limit || store.order != tt.order || z.ZCard() != 2 {
			t.Fatal(store.limit, store.order, z.ZCard())
		}
	}
}

// 模拟业务库按达分时间排序，同分先后与成员键的字典序相反。
type orderedStorage struct {
	mapStorage[int64]
	keys []string
}

func (this orderedStorage) Load(limit int64, order int8, yield func(string, int64) error) error {
	for _, key := range this.keys {
		if err := yield(key, this.mapStorage[key]); err != nil {
			return err
		}
	}
	return nil
}

func TestStorageControlsTies(t *testing.T) {
	store := orderedStorage{mapStorage[int64]{"a": 7, "b": 7, "z": 7, "low": 1}, []string{"z", "b", "a"}}
	opts := []Option{WithMaxSize(1), WithReserveSize(2), WithFullStorage()}
	z := newTestSet(t, append(opts, WithStorage(store))...)
	for i, key := range store.keys {
		if got := z.dict[key].sequence; got != uint64(i+1) {
			t.Fatalf("候补与榜内成员应按加载顺序编号，key=%s sequence=%d", key, got)
		}
	}
	for _, key := range store.keys {
		if k, _ := z.ZElement(0); k != key {
			t.Fatalf("同分递补顺序不符，得到 %q，预期 %q", k, key)
		}
		if _, err := z.ZRem(key); err != nil {
			t.Fatal(err)
		}
	}
	store.mapStorage = mapStorage[int64]{"a": 7, "b": 7, "z": 7, "low": 1}
	for _, keys := range [][]string{{"a", "a"}, {"low", "z"}, {"z", "b", "a", "low"}} {
		store.keys = keys
		if z, err := New[int64](append(opts, WithStorage(store))...); err == nil || z != nil {
			t.Fatalf("应拒绝重复、乱序或超量结果 %v", keys)
		}
	}
}

func TestSequenceRebuiltOnLoad(t *testing.T) {
	for _, order := range []int8{-1, 1} {
		store := orderedStorage{mapStorage[int64]{"a": 7, "b": 7, "z": 7}, []string{"z", "b", "a"}}
		z := newTestSet(t, WithOrder(order), WithStorage(store), WithFullStorage())
		add := func(key string) {
			t.Helper()
			if _, err := z.ZAdd(7, key); err != nil {
				t.Fatal(err)
			}
		}
		add("z")
		if z.dict["z"].sequence != 1 || z.zsl.lastSequence != 3 {
			t.Fatal("重复写同分不应消耗序号")
		}
		if _, err := z.ZIncr(1, "z"); err != nil {
			t.Fatal(err)
		}
		add("z")
		if ok, err := z.ZRem("b"); !ok || err != nil {
			t.Fatal(ok, err)
		}
		add("b")
		for i, key := range []string{"a", "z", "b"} {
			if rank, _ := z.ZRank(key); rank != int64(i) {
				t.Fatal(order, key, rank)
			}
		}
		// 模拟重启，存储返回的顺序与上个实例、键的字典序均不同。
		store.keys = []string{"b", "z", "a"}
		z = newTestSet(t, WithOrder(order), WithStorage(store), WithFullStorage())
		add("new")
		for i, key := range []string{"b", "z", "a", "new"} {
			rank, score := z.ZRank(key)
			if rank != int64(i) || score != 7 || z.dict[key].sequence != uint64(i+1) {
				t.Fatal(order, key, rank, score, z.dict[key].sequence)
			}
		}
	}
}

func TestNodeLevelStorage(t *testing.T) {
	list := zslCreate[int64](-1)
	for _, level := range []int16{1, 2, 3, 4, 5, zSkipListMaxLevel} {
		node := zslCreateNode(level, int64(level), strconv.Itoa(int(level)))
		want := int(level)
		if level == 3 {
			want = 4
		}
		if len(node.level) != int(level) || cap(node.level) != want {
			t.Fatal(level, len(node.level), cap(node.level))
		}
		list.link(node)
	}
	// 逐层摘除最高节点，核对降层后剩余节点到表尾的跨度。
	for list.length > 0 {
		first := list.header.level[0].forward
		var update [zSkipListMaxLevel]*zNode[int64]
		if list.rankFromNode(first) != 0 || list.locate(first, &update) != 0 {
			t.Fatal(first.id)
		}
		list.zslDeleteNode(first, &update)
	}
}

func TestUpdateReusesNodeAndKeepsFIFO(t *testing.T) {
	for _, order := range []int8{-1, 1} {
		z := newTestSet(t, WithOrder(order))
		step := int64(order)
		add := func(key string, score int64) {
			t.Helper()
			if got, err := z.ZAdd(score, key); err != nil || got != score {
				t.Fatal(key, score, got, err)
			}
		}
		add("a", -10*step)
		add("b", 0)
		add("c", 10*step)
		add("d", 10*step)
		b := z.dict["b"]
		seq := b.sequence
		add("b", step)
		if z.dict["b"] != b || b.sequence <= seq || b.backward != z.dict["a"] || b.level[0].forward != z.dict["c"] {
			t.Fatal("原地改分应保留节点和相邻关系，分配新序号")
		}
		// 与前驱同分可以原地更新，与后继同分必须移动到组尾。
		add("b", -10*step)
		if r, _ := z.ZRank("b"); r != 1 || b.sequence <= z.dict["a"].sequence {
			t.Fatal(order, r)
		}
		add("b", 10*step)
		add("b", 10*step)
		if z.dict["b"] != b || b != z.zsl.tail || b.backward != z.dict["d"] {
			t.Fatal("跨名次改分后应复用节点并排在旧同分成员之后")
		}
		add("b", -20*step)
		for i, key := range []string{"b", "a", "c", "d"} {
			if r, _ := z.ZRank(key); r != int64(i) {
				t.Fatal(order, key, r)
			}
		}
		if ok, err := z.ZRem("b"); !ok || err != nil {
			t.Fatal(ok, err)
		}
		z.dict["b"] = b // 刻意恢复已摘除的指针，旧后继仍在榜内。
		if r, _ := z.ZRank("b"); r != -1 {
			t.Fatal("不应返回已摘除节点的排名", r)
		}
	}
}

func TestGuardSnapshotAfterUpdate(t *testing.T) {
	store := mapStorage[int64]{"a": 30, "b": 20}
	z := newTestSet(t, WithMaxSize(2), WithReserveSize(0), WithStorage(store))
	before := z.guard.Load()
	if _, err := z.ZAdd(19, "b"); err != nil || store["b"] != 19 || *before != 20 || !z.CanEnter(20) || z.CanEnter(19) {
		t.Fatal("原地修改门槛不能改写已发布的快照", err)
	}
	if _, err := z.ZAdd(40, "c"); err != nil {
		t.Fatal(err)
	}
	// 暂留成员原地改分不应写回部分存储，回到榜内后再恢复。
	if _, err := z.ZAdd(25, "b"); err != nil {
		t.Fatal(err)
	}
	if _, ok := store["b"]; ok || z.CanEnter(30) {
		t.Fatal(store)
	}
	if _, err := z.ZAdd(35, "b"); err != nil || store["b"] != 35 || len(store) != 2 || z.CanEnter(35) || !z.CanEnter(36) {
		t.Fatal(store, err)
	}
	if ok, err := z.ZRem("c"); !ok || err != nil || store["a"] != 30 || z.CanEnter(30) || !z.CanEnter(31) {
		t.Fatal("递补后表尾应重新成为守门员", store, err)
	}
	if _, err := z.ZAdd(36, "a"); err != nil || store["a"] != 36 || store["b"] != 35 || z.CanEnter(35) || !z.CanEnter(36) {
		t.Fatal("满榜且无暂留成员时，跨名次改分仍需写回存储", store, err)
	}
}

func TestSequenceOverflowPreservesOrder(t *testing.T) {
	for _, order := range []int8{-1, 1} {
		z := newTestSet(t, WithOrder(order))
		for _, key := range []string{"z", "a", "b"} {
			if _, err := z.ZAdd(7, key); err != nil {
				t.Fatal(err)
			}
		}
		z.zsl.lastSequence = math.MaxUint64 - 1
		if _, err := z.ZAdd(7, "last"); err != nil || z.dict["last"].sequence != math.MaxUint64 {
			t.Fatal(err)
		}
		if _, err := z.ZAdd(7, "next"); err != nil {
			t.Fatal(err)
		}
		for i, key := range []string{"z", "a", "b", "last", "next"} {
			if rank, _ := z.ZRank(key); rank != int64(i) || z.dict[key].sequence != uint64(i+1) {
				t.Fatal(order, key, rank, z.dict[key].sequence)
			}
		}
		if ok, err := z.ZRem("last"); !ok || err != nil {
			t.Fatal(ok, err)
		}
	}
}

func TestReserveAndFIFO(t *testing.T) {
	store := mapStorage[int64]{"a": 10, "b": 10, "c": 10, "d": 10}
	z := newTestSet(t, WithStorage(store), WithFullStorage(), WithMaxSize(2), WithReserveSize(1))
	if z.CanEnter(10) || !z.CanEnter(11) || z.ZCard() != 2 || z.ZCount(10, 10) != 2 || len(z.ZRangeByScore(10, 10)) != 2 || len(z.ZRange(0, -1)) != 2 {
		t.Fatal(z.ZRange(0, -1))
	}
	if _, ok := z.ZScore("d"); ok {
		t.Fatal("加载超过候补上限")
	}
	if rank, _ := z.ZRank("c"); rank != -1 {
		t.Fatal(rank)
	}
	if k, _ := z.ZElement(2); k != "" {
		t.Fatal(k)
	}
	if _, err := z.ZAdd(1, "a"); err != nil {
		t.Fatal(err)
	}
	if k, _ := z.ZElement(1); k != "c" {
		t.Fatal("降分后候补未递补", k)
	}
	if ok, err := z.ZRem("b"); err != nil || !ok {
		t.Fatal(ok, err)
	}
	if k, _ := z.ZElement(0); k != "c" {
		t.Fatal(k)
	}
	if _, err := z.ZAdd(10, "a"); err != nil {
		t.Fatal(err)
	}
	if k, _ := z.ZElement(0); k != "c" {
		t.Fatal("运行期间同分应保留先后顺序", k)
	}
}

func TestPartialStoragePromotion(t *testing.T) {
	for _, order := range []int8{-1, 1} {
		store := mapStorage[int64]{}
		z := newTestSet(t, WithStorage(store), WithMaxSize(2), WithReserveSize(1), WithOrder(order))
		check := func() {
			t.Helper()
			want := mapStorage[int64]{}
			for _, row := range z.zsl.zslRange(0, 2) {
				want[row.Key] = row.Score
			}
			if !reflect.DeepEqual(store, want) {
				t.Fatalf("存储 %v，预期 %v", store, want)
			}
		}
		for _, key := range []string{"a", "b", "c", "d", "e", "f", "g"} {
			if _, err := z.ZAdd(-int64(order)*int64(key[0]), key); err != nil {
				t.Fatal(err)
			}
			check()
		}
		if _, err := z.ZAdd(-int64(order)*int64('d'), "g"); err != nil {
			t.Fatal(err)
		}
		check()
		if _, err := z.ZAdd(-int64(order)*100, "a"); err != nil {
			t.Fatal(err)
		}
		check()
		if _, err := z.ZRem("g"); err != nil {
			t.Fatal(err)
		}
		check()
		if _, err := z.ZRemRangeByRank(0, -1); err != nil {
			t.Fatal(err)
		}
		check()
		if _, err := z.ZRem("d"); err != nil {
			t.Fatal(err)
		}
		check()
	}
}

func TestGenericScores(t *testing.T) {
	type points float64
	z, err := New[points](WithStorage(mapStorage[points]{}), WithFullStorage(), WithMaxSize(2), WithReserveSize(0), WithOrder(1))
	if err != nil {
		t.Fatal(err)
	}
	z.ZAdd(3.75, "a")
	z.ZAdd(1.5, "b")
	if z.CanEnter(3.8) || !z.CanEnter(2.7) {
		t.Fatal("取整后入榜判断错误")
	}
	if value, err := z.ZIncr(-1.5, "a"); err != nil || value != 2 {
		t.Fatal(value, err)
	}
	if got := z.ZRangeByScore(2, 2); len(got) != 1 || got[0].Key != "a" {
		t.Fatal(got)
	}
	for _, v := range []points{points(math.NaN()), points(math.Inf(1)), points(math.Inf(-1))} {
		if _, err := z.ZAdd(v, "b"); err == nil || z.CanEnter(v) {
			t.Fatal(v)
		}
	}
	u, err := New[uint64](WithStorage(mapStorage[uint64]{}), WithFullStorage())
	if err != nil {
		t.Fatal(err)
	}
	u.ZAdd(math.MaxUint64, "a")
	u.ZAdd(math.MaxUint64-1, "b")
	if _, err := u.ZIncr(1, "a"); err == nil {
		t.Fatal("无符号整数溢出")
	}
	if key, score := u.ZElement(0); key != "a" || score != math.MaxUint64 {
		t.Fatal(key, score)
	}
	i, err := New[int8](WithStorage(mapStorage[int8]{}), WithFullStorage())
	if err != nil {
		t.Fatal(err)
	}
	i.ZAdd(-128, "min")
	if _, err := i.ZIncr(-1, "min"); err == nil {
		t.Fatal("有符号整数溢出")
	}
}

func TestStorageFailureAndGuard(t *testing.T) {
	failure := errors.New("apply failed")
	writes := 0
	store := &testStorage{
		set:    func(string, int64) error { writes++; return failure },
		remove: func(...string) error { writes++; return failure },
		batch:  func([]Entry[int64], ...string) error { writes++; return failure },
	}
	z := newTestSet(t, WithStorage(store), WithMaxSize(1), WithReserveSize(1))
	z.ZAdd(7, "first")
	z.ZAdd(7, "rejected")

	z.ZRem("missing")
	z.ZRemRangeByRank(1, 2)
	if writes != 0 || z.CanEnter(7) {
		t.Fatal("无变化或被拦截时不应写入")
	}
	if got := z.ZRangeByScore(7, 7); len(got) != 1 || got[0].Key != "first" || z.ZCount(7, 7) != 1 {
		t.Fatal(got)
	}
	if _, err := z.ZAdd(9, "new"); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	full := newTestSet(t, WithFullStorage(), WithStorage(store))
	if _, err := full.ZIncr(2, "first"); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, err := z.ZRem("first"); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, err := z.ZRemRangeByRank(0, -1); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if _, err := z.ZRemRangeByScore(7, 7); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	if writes != 5 || len(z.dict) != 2 {
		t.Fatal(writes, z.dict)
	}
	if k, s := z.ZElement(0); k != "first" || s != 7 {
		t.Fatal(k, s)
	}
	store.remove = func(remove ...string) error {
		if len(remove) != 1 || remove[0] != "first" {
			t.Fatal(remove)
		}
		return nil
	}
	if n, err := z.ZRemRangeByScore(7, 7); n != 1 || err != nil {
		t.Fatal(n, err)
	}
	if rank, _ := z.ZRank("second"); rank != 0 {
		t.Fatal(rank)
	}
}

func TestStorageConcurrentWriters(t *testing.T) {
	started, release := make(chan struct{}), make(chan struct{})
	last := int64(7)
	z := newTestSet(t, WithFullStorage(), WithStorage(&testStorage{set: func(key string, score int64) error {
		if last == 7 {
			close(started)
			<-release
		}
		if key != "first" || score != last+1 {
			t.Errorf("错误的增量结果 %v", score)
		}
		last = score
		return nil
	}}))
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if _, err := z.ZIncr(1, "first"); err != nil {
				t.Error(err)
			}
		}()
	}
	<-started
	read := make(chan int64, 1)
	go func() { s, _ := z.ZScore("first"); read <- s }()
	select {
	case s := <-read:
		if s != 7 {
			t.Error(s)
		}
	case <-time.After(3 * time.Second):
		t.Error("存储写入阻塞了读操作")
	}
	close(release)
	wg.Wait()
	if s, _ := z.ZScore("first"); s != 27 || last != 27 {
		t.Fatal(s, last)
	}
}

// basicStorage 不支持原子替换，任何尝试写库的操作都将导致测试失败。
type basicStorage struct{}

func (this basicStorage) Load(int64, int8, func(string, int64) error) error { return nil }
func (this basicStorage) Get(string) (int64, bool, error)                   { return 0, false, nil }
func (this basicStorage) Set(string, int64) error                           { panic("unexpected Set") }
func (this basicStorage) Delete(...string) error                            { panic("unexpected Delete") }

func TestAtomicStorageRequired(t *testing.T) {
	store := WithStorage(basicStorage{})
	if z, err := New[int64](store, WithMaxSize(1)); z != nil || !errors.Is(err, ErrAtomicStorageRequired) {
		t.Fatal(z, err)
	}
	newTestSet(t, store, WithMaxSize(1), WithFullStorage())
	newTestSet(t, store)
	failure := errors.New("transaction aborted")
	calls := 0
	storage := &testStorage{batch: func(set []Entry[int64], remove ...string) error {
		calls++
		if len(set) != 1 || set[0].Key != "new" || len(remove) != 1 || remove[0] != "second" {
			t.Fatal(set, remove)
		}
		return failure
	}}
	opts := []Option{WithStorage(storage), WithMaxSize(1), WithReserveSize(1)}
	z := newTestSet(t, opts...)
	if _, err := z.ZAdd(11, "new"); !errors.Is(err, failure) {
		t.Fatal(err)
	}
	restored := newTestSet(t, opts...)
	if calls != 1 || !reflect.DeepEqual(z.zsl.zslRange(0, 1), restored.zsl.zslRange(0, 1)) {
		t.Fatal(calls, z.dict, restored.dict)
	}
}

func TestFloatingBusinessScores(t *testing.T) {
	z, err := New[float64]()
	if err != nil {
		t.Fatal(err)
	}
	for key, score := range map[string]float64{"a": -10.75, "b": -0.75, "c": 10.99, "d": 1e26, "e": 1e30} {
		if got, err := z.ZAdd(score, key); err != nil || got != math.Trunc(score) {
			t.Fatal(key, got, err)
		}
	}
	if k, s := z.ZElement(0); k != "e" || s != 1e30 {
		t.Fatal(k, s)
	}
	if k, s := z.ZElement(1); k != "d" || s != 1e26 {
		t.Fatal(k, s)
	}
}

func TestBusinessScoreRanges(t *testing.T) {
	type points float64
	for _, order := range []int8{-1, 1} {
		z, err := New[points](WithOrder(order))
		if err != nil {
			t.Fatal(err)
		}
		for key, score := range map[string]points{"negative": -10.75, "zero": -0.9, "positive": 10.2, "next": 11, "large": 1e30} {
			if _, err = z.ZAdd(score, key); err != nil {
				t.Fatal(err)
			}
		}
		for key, probe := range map[string]points{"negative": -10.25, "zero": 0.4, "positive": 10.9, "large": 1e30} {
			nodes := z.ZRangeByScore(probe, probe)
			if len(nodes) != 1 || nodes[0].Key != key || z.ZCount(probe, probe) != 1 {
				t.Fatalf("order=%d probe=%v nodes=%v", order, probe, nodes)
			}
		}
		if n, err := z.ZRemRangeByScore(-10.99, -10.1); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if n, err := z.ZRemRangeByScore(10.1, 10.99); err != nil || n != 1 {
			t.Fatal(n, err)
		}
		if z.ZCard() != 3 || z.ZCount(0, 0) != 1 || z.ZCount(11, 11) != 1 {
			t.Fatal(z.ZRange(0, -1))
		}
	}
	// 整数分数不能经过 float64 取整。
	z := newTestSet(t)
	z.ZAdd(1<<53, "a")
	z.ZAdd(1<<53+1, "b")
	if n, err := z.ZRemRangeByScore(1<<53+1, 1<<53+1); err != nil || n != 1 {
		t.Fatal(n, err)
	}
	if k, _ := z.ZElement(0); k != "a" {
		t.Fatal(k)
	}
}

func TestIndexMismatchStopsBeforeStorage(t *testing.T) {
	for _, missing := range []bool{false, true} {
		store := mapStorage[int64]{"a": 100, "b": 100}
		z := newTestSet(t, WithStorage(store), WithFullStorage())
		// 字典缺项，或字典指向一个同键同分但不在跳表中的节点。
		if missing {
			delete(z.dict, "a")
		} else {
			z.dict["a"] = &zNode[int64]{id: "a", score: 100, sequence: z.dict["a"].sequence}
		}
		before := z.ZRange(0, -1)
		if _, err := z.ZAdd(101, "a"); !errors.Is(err, ErrIndexMismatch) {
			t.Fatal(err)
		}
		if _, err := z.ZIncr(1, "a"); !errors.Is(err, ErrIndexMismatch) {
			t.Fatal(err)
		}
		if ok, err := z.ZRem("a"); ok || !errors.Is(err, ErrIndexMismatch) {
			t.Fatal(ok, err)
		}
		if n, err := z.ZRemRangeByScore(100, 100); n != 0 || !errors.Is(err, ErrIndexMismatch) {
			t.Fatal(n, err)
		}
		if n, err := z.ZRemRangeByRank(0, -1); n != 0 || !errors.Is(err, ErrIndexMismatch) {
			t.Fatal(n, err)
		}
		if !reflect.DeepEqual(before, z.ZRange(0, -1)) || len(store) != 2 || store["a"] != 100 || store["b"] != 100 {
			t.Fatal(z.ZRange(0, -1), store)
		}
	}
}

// 模拟同一整数分组内的小数偏移。高层不能跳过目标，底层不能因小数不同提前停止。
func TestLocateIntegerBoundary(t *testing.T) {
	for _, order := range []int8{-1, 1} {
		for _, base := range []float64{-1e14, -100, 0, 100, 1e14} {
			list := zslCreate[float64](order)
			list.rng.Seed(42)
			list.zslInsert(base-float64(order), "before")
			list.zslInsert(base+float64(order), "after")
			var nodes []*zNode[float64]
			for i := 0; i < 32; i++ {
				nodes = append(nodes, list.zslInsert(base, strconv.Itoa(i)))
			}
			// 直接在跳表层注入偏移，保持整数分组和组内次序不变。
			for i, node := range nodes {
				node.score += math.Copysign(float64(i%3)/4, base)
			}
			for i, node := range nodes {
				var update [zSkipListMaxLevel]*zNode[float64]
				want := int64(i + 1)
				if list.rankFromNode(node) != want || list.locate(node, &update) != want {
					t.Fatalf("order=%d base=%g key=%s", order, base, node.id)
				}
				for level := range node.level {
					if update[level] == nil || update[level].level[level].forward != node {
						t.Fatal(order, base, node.id, level)
					}
				}
			}
		}
	}
}

// 大数的相邻浮点值可相差多个整数。只移动指定节点，保留两侧分数和同分顺序。
func TestLocateAdjacentFloatScores(t *testing.T) {
	for _, order := range []int8{-1, 1} {
		testLocateAdjacent(t, order, 1e30, math.Nextafter(1e30, 0), math.Nextafter(1e30, math.Inf(1)))
		testLocateAdjacent(t, order, 1e14, math.Nextafter32(1e14, 0), math.Nextafter32(1e14, math.MaxFloat32))
	}
}

func testLocateAdjacent[T ~float32 | ~float64](t *testing.T, order int8, base, low, high T) {
	t.Helper()
	store := mapStorage[T]{}
	z, err := New[T](WithOrder(order), WithStorage(store), WithFullStorage())
	if err != nil {
		t.Fatal(err)
	}
	z.zsl.rng.Seed(42)
	first, last := low, high
	if order < 0 {
		first, last = high, low
	}
	add := func(key string, score T) {
		t.Helper()
		if got, err := z.ZAdd(score, key); err != nil || got != score {
			t.Fatal(key, got, err)
		}
	}
	add("first", first)
	add("last", last)
	want := []string{"first"}
	for i := 0; i < 128; i++ {
		key := strconv.Itoa(i)
		add(key, base)
		if key != "63" {
			want = append(want, key)
		}
	}
	want = append(want, "last")
	// 逐一验证只读查名次和写操作定位的结果相同，且各层前驱能摘除目标。
	for i := 0; i < 128; i++ {
		key := strconv.Itoa(i)
		node := z.dict[key]
		var update [zSkipListMaxLevel]*zNode[T]
		rank := z.zsl.locate(node, &update)
		if got, score := z.ZRank(key); got != int64(i+1) || score != base || rank != got {
			t.Fatal(order, key, rank, got, score)
		}
		for level := range node.level {
			if update[level] == nil || update[level].level[level].forward != node {
				t.Fatal(order, key, level)
			}
		}
	}
	add("63", last)
	if got, err := z.ZIncr(first-last, "63"); err != nil || got != first {
		t.Fatal(got, err)
	}
	if rank, _ := z.ZRank("63"); rank != 1 || z.ZCard() != 130 {
		t.Fatal(rank, z.ZCard())
	}
	if ok, err := z.ZRem("63"); !ok || err != nil {
		t.Fatal(ok, err)
	}
	if _, ok := store["63"]; ok || len(store) != len(want) || z.ZCard() != int64(len(want)) {
		t.Fatal(ok, len(store), z.ZCard())
	}
	if store["first"] != first || store["last"] != last {
		t.Fatal(store["first"], store["last"])
	}
	for i, key := range want {
		if got, score := z.ZElement(int64(i)); got != key || score != store[key] {
			t.Fatal(order, i, got, score, key, store[key])
		}
	}
}

// 高密度同分组内反复移动、删除、重新加入，核对每个键的唯一性、分数和名次。
func TestUniqueMemberAfterScoreChanges(t *testing.T) {
	for _, order := range []int8{-1, 1} {
		store := mapStorage[float64]{}
		z, err := New[float64](WithStorage(store), WithFullStorage(), WithOrder(order))
		if err != nil {
			t.Fatal(err)
		}
		want := mapStorage[float64]{}
		rng := rand.New(rand.NewSource(432))
		scores := []float64{-1e30, -100.25, -1, 0, 1, 100.75, 1e14, 1e30}
		for i := 0; i < 10000; i++ {
			key := strconv.Itoa(rng.Intn(256))
			if rng.Intn(4) == 0 {
				_, exists := want[key]
				if ok, err := z.ZRem(key); ok != exists || err != nil {
					t.Fatal(i, key, ok, err)
				}
				delete(want, key)
			} else {
				value := scores[rng.Intn(len(scores))]
				if _, err := z.ZAdd(value, key); err != nil {
					t.Fatal(i, key, err)
				}
				want[key] = math.Trunc(value)
			}
			if int64(len(want)) != z.ZCard() || len(z.dict) != len(want) {
				t.Fatal(i, len(want), z.ZCard(), len(z.dict))
			}
			if i%100 != 99 {
				continue
			}
			if !reflect.DeepEqual(want, store) {
				t.Fatal(i, store)
			}
			for rank, row := range z.ZRange(0, -1) {
				expected, exists := want[row.Key]
				got, score := z.ZRank(row.Key)
				if !exists || expected != row.Score || got != int64(rank) || score != expected {
					t.Fatal(i, rank, row, got, score)
				}
			}
		}
	}
}
