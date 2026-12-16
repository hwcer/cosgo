# cosgo/zset

`ZSet[T]` 使用跳表维护排名，用字典按成员查分。默认使用纯内存。内置的 Redis 持久化适配器通过 `WithStorage(zredis.New[T](client, key, order))` 显式启用，创建时自动加载，之后同步写入。初始化由存储决定同分顺序，运行期间由内存维护排名。

## 创建

```go
// 默认降序，不限人数，纯内存
scores, err := zset.New[float64]()
if err != nil {
    return err
}
if _, err = scores.ZAdd(1e25, "alice"); err != nil {
    return err
}
```

```go
// 全量保存，内存显示前 1000 名
store := zredis.New[int64](client, "scores", -1) // 降序，整数榜默认尽量保留达分顺序
scores, err := zset.New[int64](
    zset.WithMaxSize(1000),
    zset.WithReserveSize(10), // 默认 10，可省略
    zset.WithStorage(store),
    zset.WithFullStorage(),
)
if err != nil {
    return err
}
score, err := scores.ZIncr(15, "alice")
if err != nil {
    return err
}
```

- 导入路径为 `github.com/hwcer/cosgo/zset` 和 `github.com/hwcer/cosgo/zset/zredis`。Redis 客户端使用 `github.com/go-redis/redis/v8`。
- `T` 支持所有整数类型、`float32`、`float64` 以及底层为这些类型的自定义类型。拒绝非有限分数和整数累加溢出。
- `WithOrder` 负数降序，正数升序，不能为 0。存储实现 `Order() int8` 时，集合自动沿用它的排序方向，同时指定不同方向会在创建时报错。其他情况默认降序。
- `WithMaxSize` 限制可见成员数。默认 0 表示无限制，不能为负。
- `WithReserveSize` 设置候补人数，默认 10，0 关闭，不能为负。未限制人数时忽略该选项。
- `WithStorage` 的分数类型必须与 `New[T]` 一致。加载失败返回错误，调用者不会拿到只加载了一部分的集合。

## 分数精度

业务分数只使用整数部分。`ZAdd`、`ZIncr`、`CanEnter` 和加载都向零取整。分数与增量分别取整，100.75 分写入后为 100，增加或减少 0.25 都保持 100。`ZRangeByScore`、`ZRangeByScoreWithCallback`、`ZCount` 和 `ZRemRangeByScore` 的上下界也分别向零取整。用 `100.25` 作上下界会命中所有可见的 100 分成员。只修改或删除其中一人时，用成员键调用 `ZAdd`、`ZIncr` 或 `ZRem`。

成员字典按键直接引用跳表节点，分数只在节点中维护。改分或删除前先定位原节点，确认无误后才写入存储。若成员索引与跳表不一致，操作返回 `zset.ErrIndexMismatch` 并停止，避免重复插入或误报删除成功。此时应核对数据源并重建集合。

浮点型可以表示超出 `int64` 的数量级。范围内的整数累加会检查目标类型能否精确表示结果。例如 `float32` 的 16777216 加 1 返回 `zset.ErrScorePrecision`，分数保持不变。浮点榜超出 `int64` 范围后按浮点精度排序，非零整数增量若被完全舍去也返回该错误。

## 持久化范围

| 行为 | 纯内存 | WithStorage | WithStorage + WithFullStorage |
| --- | --- | --- | --- |
| 被守门员拒绝的新成员 | 忽略 | 忽略 | 仅写入存储 |
| 跌出候补范围 | 等待内存清理 | 从存储移除，内存延迟清理 | 保留存储记录，内存延迟清理 |
| 启动加载 | 空集合 | 加载榜内及候补 | 加载榜内及候补 |
| ZIncr | 返回错误 | 返回错误 | 内存未命中时按键读取原分，再累加 |
| ZRem | 删除内存成员 | 同步删除 | 支持删除仅存在于存储的成员 |

**只有启用 `WithFullStorage()` 才能调用 `ZIncr`**。其他模式包括无限容量的纯内存集合，均返回 `zset.ErrFullStorageRequired`，可用 `errors.Is` 判断。零增量也遵循此规则。全量模式下，零增量读取已有分数，缺少成员时仅在不限人数的集合中创建 0 分成员。

全量模式默认关闭。开启时须同时指定 `WithStorage`。显式范围删除只影响当前可见区间内的成员，按成员键同步删除。普通查询只读内存。发生降分或删除时，内存中的候补成员可以递补，已淘汰到存储中的成员需再次写入或重建集合才参与排名。

## 排序和容量

显示前 1000 名且使用默认候补容量时，启动加载前 1010 名。第 1001 至 1010 名可递补，`ZRank` 对这些成员返回 -1。第 1010 名是内存守门员。候补耗尽时不会自动从数据库补位。

- 同分按进入该分数的顺序排列。每个集合独立分配递增的 `uint64` 序号，升序榜和降序榜都让序号小的成员排在前面。重复写入相同分数保留序号，改分或删除后重入会获得新序号。序号耗尽时，按当前排名从 1 重新编号。
- 序号只存在于内存。改分后若原位置仍符合排序和同分顺序，直接更新节点。需要移动或删除时，按整数分和序号定位各层前驱并核对节点指针。移动时复用节点和原有层数。
- `ZRank` 通过成员键取得节点，核对前驱指针，沿跳表向后累计跨度计算名次。同分成员的名次查询、改分和删除的期望时间复杂度均为 O(log N)。
- 节点按跳表层数分别内联 1、2 或 4 层，超过 4 层时单独分配层数组。原地改分和跨名次移动都沿用已有层数组。
- 榜内和候补都满员后，新成员必须严格优于最后一名候补才能进入内存。候补数为 0 时，以最后一名可见成员为准。已缓存的成员可以更新或降分。
- `CanEnter` 无锁预检新成员的内存入榜资格。全量模式下仍应提交全部写入，不能用这个结果跳过持久化。
- 超出候补范围的成员暂留在内存中，累积到 100 个时批量淘汰。`ZScore` 可以读到暂留成员，排名、计数和范围操作只处理可见成员。
- 写入返回实际保存的分数。普通模式拒绝新成员时返回 `0, nil`，全量模式即使只写入存储也返回保存的分数。0 是有效分数，查询入榜状态请使用 `ZRank`。

## 存储接口

```go
type Storage[T Number] interface {
    Load(limit int64, order int8, yield func(key string, score T) error) error
    Get(key string) (score T, ok bool, err error)
    Set(key string, score T) error
    Delete(keys ...string) error
}

// 限制人数且未开启全量持久化时需要同时实现。
type AtomicStorage[T Number] interface {
    Storage[T]
    SetAndDelete(set []Entry[T], remove ...string) error
}
```

### 初始化同分顺序

`Load` 先按分数方向和业务同分规则排序，再截取前 `limit` 名，按顺序调用 `yield`。不限人数时传 0，返回全部。集合按回调顺序从 1 分配新序号，候补也参与编号。重启后同分顺序由本次加载顺序决定，加载期间不回写。回调失败立即返回错误。集合拒绝重复成员、分数乱序和超出加载上限的结果。

例如业务库按战力降序、达分时间升序排列，同一时间再按用户 ID 排序。若要求严格恢复达分先后，业务库可以使用递增序号，分数不变时保留原序号。

```sql
SELECT uid, power FROM users
ORDER BY power DESC, power_time ASC, uid ASC
LIMIT 1010
```

### 同步写入

每个存储键由一个集合实例负责写入。普通模式只持久化榜内和候补，成员被替换时同步保存递补者并移除被替换者。全量模式只在显式删除时调用 `Delete`。业务表实现应自行定义删除分数的行为，避免误删整个用户记录。

普通限容量榜要求存储实现 `AtomicStorage[T]`。递补和淘汰须在同一事务内提交，缺少接口时创建返回 `zset.ErrAtomicStorageRequired`。无限容量和全量存储只需基础接口。

写操作串行执行。定位、校验和存储等待期间，查询仍可读取上一次提交的状态。提交内存变更时才阻塞查询，`CanEnter` 始终无锁读取独立的门槛快照。存储报错时内存不变。网络超时可能导致提交结果不明，重试增量前应先核实存储状态。

若存储对分数精度或范围有限制，可以实现 `ValidateScore(score T) error`。普通限容量榜中有等待淘汰的成员时，更新已有成员会先调用该方法，避免暂留内存的分数在日后递补时无法保存。校验应只检查分数，不修改存储。

### Redis ZSET

```go
store := zredis.New[float64](client, "power", -1, zredis.WithTiebreak())
scores, err := zset.New[float64](
    zset.WithStorage(store),
    zset.WithMaxSize(1000),
    zset.WithFullStorage(),
)
```

- 整数榜默认启用同分排序。浮点榜默认使用 Redis 原生顺序，可通过 `zredis.WithTiebreak()` 启用。内存中的同分成员始终先到先得。
- 分数优先于同分顺序。整数类型的原分无法无损转成 Redis 的 `float64` 时拒绝写入。浮点榜保留其类型可表达的整数部分，不限制在 `int64` 范围内。
- 启用同分排序时，Redis 最多使用半分的小数偏移。正分向上偏移，负分向下偏移。按升降序分别分配先后位置。`Get` 和 `Load` 都先去除偏移，再转换回业务分数。单个成员的查找、更新和删除使用原始成员键，无须知道其排序偏移。
- 同分组末端没有空位时，最多重排 1024 个既有成员，回收已释放的位置。没有可用小数位、位置仍不足或同分组过大时，允许相同的 Redis 分数。重启后这些成员按 Redis 原生规则排列，升序按成员键字典序，降序按逆字典序。写入不会因同分空间不足失败。
- 主键是一个 ZSET，成员名保持原样。加载按排名分页，每页最多 1024 名。显示 1000 名且候补 10 名时，只取前 1010 条。
- 首次写入会用字符串键 `<key>:zredis:format` 标记编码版本、分数类型、排序方向和同分模式，读取空榜不写库。主键和格式键应一同管理。已有数据缺少标记或格式不符时返回 `zredis.ErrStorageFormat`。切换格式时用新键，从业务数据或旧格式读取器还原原分后导入。旧键不会被自动覆盖。

## API 与迁移

| 原用法 | 新用法 |
| --- | --- |
| `z := zset.New()` | `z, err := zset.New[int64]()` |
| `z := zset.New(1)` | `z, err := zset.New[int64](zset.WithOrder(1))` |
| `z := zset.NewWithMaxSize(100, -1)` | `z, err := zset.New[int64](zset.WithMaxSize(100))` |
| `*zset.ZSet`、`zset.ZNode` | `*zset.ZSet[int64]`、`zset.ZNode[int64]` |
| `s := z.ZAdd(10, key)` | `s, err := z.ZAdd(10, key)` |

排名从 0 开始。排名区间和分数区间均包含两端。排名区间支持负索引，-1 指最后一名。回调遍历快照，允许在回调中写入。

```go
z.ZAdd(score T, key string) (T, error)
z.ZIncr(delta T, key string) (T, error)
z.ZRem(key string) (bool, error)
z.ZRemRangeByRank(start, end int64) (int64, error)
z.ZRemRangeByScore(min, max T) (int64, error)
z.CanEnter(score T) bool

z.ZScore(key string) (score T, ok bool)
z.ZRank(key string) (rank int64, score T) // 不可见时 rank 为 -1
z.ZElement(rank int64) (key string, score T)
z.ZRange(start, end int64) []ZNode[T]
z.ZRangeWithCallback(start, end int64, f func(T, string))
z.ZRangeByScore(min, max T) []ZNode[T]
z.ZRangeByScoreWithCallback(min, max T, f func(T, string))
z.ZCard() int64
z.ZCount(min, max T) int64
```
