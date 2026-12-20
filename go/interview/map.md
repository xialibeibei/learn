# map 面试题

> map 的考法分两代：Go 1.23 及以前是 `hmap + bmap` 链地址法，Go 1.24 起换成了 **Swiss Table**。
> 面试时先问清楚版本，或者主动说明「1.24 之前是⋯⋯1.24 之后改成了⋯⋯」，这是当前最容易加分的点。

## 速查表

| 问题 | 一句话答案 |
|------|-----------|
| 底层实现（≤1.23） | hmap + 桶数组，每桶 8 个槽，tophash 加速比较，溢出桶串成链 |
| 底层实现（≥1.24） | Swiss Table：group（8 槽）+ 控制字，字级并行探测，可扩展哈希的目录结构 |
| 扩容触发（≤1.23） | 负载因子 > 6.5 → 翻倍扩容；溢出桶过多 → 等量扩容整理碎片 |
| 是否并发安全 | 否。并发写触发 `fatal error: concurrent map writes`，**无法 recover** |
| 遍历是否有序 | 无序，且每次起点随机（语言层面刻意为之） |
| 能否取元素地址 | 不能，`&m[k]` 编译报错（元素可能因扩容被搬走） |
| 删除元素会缩容吗 | 不会，内存不归还，需要重建 map |

---

## 1. Go 1.23 及以前：hmap + bmap

```go
// runtime/map.go（Go 1.23）
type hmap struct {
	count     int    // 元素个数，len(m) 直接读它
	flags     uint8  // 状态位：iterator/oldIterator/hashWriting/sameSizeGrow
	B         uint8  // 桶数量的对数，桶数 = 2^B
	noverflow uint16 // 溢出桶的近似数量
	hash0     uint32 // 哈希种子，随机化防碰撞攻击
	buckets    unsafe.Pointer // 当前桶数组
	oldbuckets unsafe.Pointer // 扩容期间的旧桶数组
	nevacuate  uintptr        // 搬迁进度计数
	extra     *mapextra
}

type bmap struct {
	tophash [8]uint8
	// 编译期追加：keys [8]K；elems [8]V；overflow *bmap
}
```

**几个高频细节**：

1. **一个桶存 8 个键值对**，`tophash` 存哈希高 8 位，比较时先比这一字节，不等就跳过，避免昂贵的完整 key 比较。
2. **key 和 value 分开连续存放**（`k0k1...k7v0v1...v7`）而不是交错存放，是为了消除内存对齐填充。例如 `map[int64]int8` 交错存会因对齐浪费大量空间。
3. **key 或 value 超过 128 字节时改存指针**，避免桶体积过大。
4. 定位过程：`hash & (2^B - 1)` 取低 B 位选桶，`hash >> 56` 取高 8 位当 tophash 在桶内探测，桶满了走 `overflow` 链。

### 扩容

| 类型 | 触发条件 | 行为 |
|------|---------|------|
| 增量扩容 | 元素数 / 桶数 > 6.5（负载因子） | `B+1`，桶数翻倍 |
| 等量扩容 | 溢出桶过多（`noverflow ≥ 2^min(B,15)`） | 桶数不变，重新排布消除碎片 |

等量扩容存在的原因：大量「插入后删除」会让元素稀疏地散落在长溢出链上，负载因子不高但查询变慢，此时重排即可。

**渐进式搬迁**：扩容不是一次搬完（那样会长时间卡顿），而是在每次写入/删除时由 [growWork](https://github.com/golang/go/blob/master/src/runtime/map.go) 搬 1～2 个桶（当前要操作的桶 + `nevacuate` 指向的桶）。搬迁期间读操作要同时查新旧两个桶数组。

调用链：mapassign → hashGrow（分配新桶、挂 oldbuckets） → growWork → evacuate（把一个旧桶拆分到新桶的 x/y 两半）。

---

## 2. Go 1.24 起：Swiss Table

Go 1.24 把 map 换成基于 [Swiss Tables](https://abseil.io/about/design/swisstables) 的实现（`internal/runtime/maps`），这是近十年 map 最大的一次改动。

**结构变化**：

- 最小单位是 **group = 8 个槽 + 1 个 64 位控制字**。控制字的每个字节记录对应槽的状态：空、已删除、或 key 哈希的低 7 位（h2）。
- 查找时把控制字当成一个 64 位整数做位运算，**一条指令并行比较 8 个槽**，比逐个比 tophash 更快。
- 上层是「可扩展哈希（extendible hashing）」的目录：`directory → table → groups`。扩容时只分裂单个 table，而不是整体翻倍。
- 元素数 ≤ 8 的小 map 直接用单个 group，省掉目录层。

**性能收益**（官方数据）：查询命中约快 30%，未命中和插入也有明显提升，内存占用略降。

**没变的部分**（面试常追问）：
- 遍历顺序依旧随机
- 依旧并发不安全
- 依旧不能取元素地址
- 依旧不会自动缩容

**面试怎么答**：先讲清楚旧实现的桶 + tophash + 渐进式扩容（这是绝大多数面试官期待的答案），再补一句「Go 1.24 换成了 Swiss Table，用控制字做字级并行探测，可扩展哈希取代了整体翻倍扩容」。

---

## 3. 为什么 map 并发不安全？

```go
m := make(map[int]int)
var wg sync.WaitGroup
for i := 0; i < 100; i++ {
	wg.Add(1)
	go func(i int) { defer wg.Done(); m[i] = i }(i)
}
wg.Wait()
// fatal error: concurrent map writes
```

运行时在 `hmap.flags` 上打了 `hashWriting` 标记，写入前检测到该标记就直接 `throw`。注意这是 **fatal error 不是 panic，`recover` 拦不住，整个进程挂掉**。

设计取舍：给 map 内建加锁会让单协程场景（绝大多数）白白付出成本，官方选择「不安全但快」，需要并发时自己加锁。

**三种解法对比**：

| 方案 | 适用场景 | 说明 |
|------|---------|------|
| `sync.RWMutex + map` | 通用，读写都不算极端 | 最简单，先用这个 |
| `sync.Map` | 读多写少、或 key 集合稳定 | 见下 |
| 分片锁（sharded map） | 高并发写 | 按 key 哈希分 N 个 `RWMutex + map`，锁竞争降到 1/N |

```go
// 分片 map 的核心
type ShardedMap struct {
	shards [256]struct {
		sync.RWMutex
		m map[string]any
	}
}

func (s *ShardedMap) shard(key string) int {
	return int(fnv32(key) % 256)
}
```

**关于 sync.Map**：Go 1.24 起底层已从「read/dirty 双 map」换成 **HashTrieMap**（并发哈希树），解决了旧实现在写多场景下 dirty 提升开销大的问题。使用姿势不变，细节见 [sync 包](./sync.md)。

---

## 4. 为什么遍历是无序的？

两层原因：
1. **哈希本身无序**：元素落在哪个桶取决于哈希值，与插入顺序无关。
2. **起点被刻意随机化**：[mapiterinit](https://github.com/golang/go/blob/master/src/runtime/map.go) 用 `fastrand` 随机选择起始桶和桶内起始槽位。

第 2 点是故意的：如果不随机，开发者会不自觉地依赖某个「碰巧稳定」的顺序，日后扩容或换实现就会大面积出 bug。

```go
// 需要有序遍历：取出 key 排序
keys := make([]string, 0, len(m))
for k := range m {
	keys = append(keys, k)
}
sort.Strings(keys)     // 或 Go 1.21+ 的 slices.Sorted(maps.Keys(m))
for _, k := range keys {
	fmt.Println(k, m[k])
}
```

**追问：遍历中删除/新增元素安全吗？**
- 删除安全：还没遍历到的 key 被删掉就不会再出现。
- 新增不确定：新元素**可能**被遍历到，也可能不会，行为未定义，不要依赖。

---

## 5. map 的删除与内存回收

```go
delete(m, key)  // 只是把槽位标记为空，桶数组不会缩小
clear(m)        // Go 1.21+，删除所有元素，同样不缩容
```

**面试题：一个存过 1000 万条数据的 map，删光之后内存会降下来吗？**
不会。`hmap` 的桶数组（以及 Swiss 实现的目录/table）不会归还给堆，只有整个 map 变成不可达时才会被 GC 回收。

**解法**：
```go
// 1. 重建
newM := make(map[string]V, len(m))
for k, v := range m { newM[k] = v }
m = newM

// 2. 值改存指针，让大对象能被单独回收
m := map[string]*BigStruct{}
delete(m, k) // BigStruct 立即可回收，只有指针槽位残留
```

**延伸**：这也是「大 map 拖慢 GC」的来源。GC 需要扫描 map 中的指针，key/value 都是非指针类型（如 `map[int]int`）时运行时会标记为无指针从而跳过扫描，所以能用值类型就别用指针类型做 key/value。

---

## 6. 其他高频小题

**Q：`m[k]` 取不存在的 key 会 panic 吗？**
不会，返回值类型的零值。用 comma-ok 区分「不存在」和「值就是零值」：

```go
v, ok := m[k]
```

**Q：为什么不能 `&m[k]`？**
map 扩容会搬迁元素，之前的地址会失效，所以语言直接禁止取址。想改结构体字段有两个办法：

```go
// 1. 取出改完再写回
v := m[k]
v.Field = 1
m[k] = v

// 2. 值存指针
m := map[string]*T{}
m[k].Field = 1
```

**Q：`m[k]++` 对 `map[string]int` 合法吗？**
合法，编译器展开成读-改-写，不是取地址。

**Q：map 的 key 有什么限制？**
必须是可比较类型。`float64` 能做 key 但要小心 `NaN != NaN`（写进去就再也取不出来）；`interface{}` 做 key 时，塞入 slice/map/func 会运行时 panic。

**Q：如何统计 map 占用内存？**
没有直接 API，估算方式是「桶数 × (8 × (1 + keySize + valSize) + 指针)」。实测用 `runtime.ReadMemStats` 前后取差，或 pprof heap，见 [性能优化](./performance.md)。

**Q：`len(m)` 是 O(1) 吗？**
是，直接读 `hmap.count`。

---

## 7. 手写题：LRU Cache

map + 双向链表，几乎必考。

```go
// LRUCache 基于 map + 双向链表实现的 O(1) LRU 缓存
//
// 实现要点：
// 1. map 提供 O(1) 定位，链表维护访问顺序（头部最新，尾部最旧）
// 2. Get 命中后把节点移到头部
// 3. Put 超容量时淘汰尾节点，同时删除 map 中对应 key
type entry struct {
	key        string
	val        any
	prev, next *entry
}

type LRUCache struct {
	cap        int
	m          map[string]*entry
	head, tail *entry // 哨兵节点，省掉边界判断
}

func NewLRU(capacity int) *LRUCache {
	h, t := &entry{}, &entry{}
	h.next, t.prev = t, h
	return &LRUCache{cap: capacity, m: make(map[string]*entry, capacity), head: h, tail: t}
}

func (c *LRUCache) Get(key string) (any, bool) {
	e, ok := c.m[key]
	if !ok {
		return nil, false
	}
	// 2. 命中后移到头部
	c.remove(e)
	c.insertFront(e)
	return e.val, true
}

func (c *LRUCache) Put(key string, val any) {
	if e, ok := c.m[key]; ok {
		e.val = val
		c.remove(e)
		c.insertFront(e)
		return
	}
	// 3. 超容量先淘汰尾节点
	if len(c.m) >= c.cap {
		old := c.tail.prev
		c.remove(old)
		delete(c.m, old.key)
	}
	e := &entry{key: key, val: val}
	c.m[key] = e
	c.insertFront(e)
}

func (c *LRUCache) remove(e *entry) {
	e.prev.next, e.next.prev = e.next, e.prev
}

func (c *LRUCache) insertFront(e *entry) {
	e.next, e.prev = c.head.next, c.head
	c.head.next.prev, c.head.next = e, e
}
```

**追问**：并发安全怎么办？外层加 `sync.Mutex`（读操作也会改链表，所以 RWMutex 没用）。生产环境直接用 [hashicorp/golang-lru](https://github.com/hashicorp/golang-lru) 或 [ristretto](https://github.com/dgraph-io/ristretto)。

---

## 参考

- [Go maps in action](https://go.dev/blog/maps)
- [Faster Go maps with Swiss Tables（Go 1.24 官方博客）](https://go.dev/blog/swisstable)
- [runtime/map.go 源码](https://github.com/golang/go/blob/master/src/runtime/map.go)
