package pico

import (
	"sync"
	"time"
)

// pico 幂等表的容量与清理阈值（审计 CHA-112，本次扩容并去除 O(n) 淘汰）。
//
// 旧实现是两张全局 map：达到阈值时扫全表删除过期项，达到容量上限时再扫
// 全表找"最旧"条目——消息量越大越慢，且 ≥8192 后每条消息都要 O(n)。
// 新实现把容量与清理成本摊到 picoDedupShards 个分片，每片用定长 FIFO 环
// 按插入顺序 O(1) 摊销淘汰最旧项，热路径不再扫全表。
const (
	// picoDedupShards 是幂等表分片数（固定 64，降低锁竞争）。
	picoDedupShards = 64
	// picoDedupSweepThreshold 是触发 TTL 过期清理的总条目阈值（分摊到各分片）。
	picoDedupSweepThreshold = 8192
	// picoMaxSentMessageIDs 是已发送消息去重表的总容量上限。
	picoMaxSentMessageIDs = 65536
	// picoMaxInboundSeen 是入站消息幂等表的总容量上限。
	picoMaxInboundSeen = 65536
	// picoSentDedupTTL 是已发送消息去重的保留窗口。
	picoSentDedupTTL = 10 * time.Minute
	// picoInboundDedupTTL 是入站消息幂等的保留窗口。
	picoInboundDedupTTL = 30 * time.Minute
)

// dedupRingEntry 是分片 FIFO 环中的一个插入记录。
// at 用于识别该记录是否仍对应当前 map 中的时间戳（条目被刷新后旧记录变陈旧）。
type dedupRingEntry struct {
	key string
	at  time.Time
}

// dedupShard 是幂等表的一个分片：map 负责 O(1) 查重，定长环形缓冲负责
// O(1) 摊销淘汰最旧条目。
type dedupShard struct {
	mu    sync.Mutex
	items map[string]time.Time
	ring  []dedupRingEntry
	head  int
	count int
}

// dedupTable 是分片的有界 TTL 去重表，并发安全。
//
// 条目容量为上限而非预分配；环形缓冲在首次写入时按每片容量一次性分配
// （每片约几百条，整体为 KB 级）。
type dedupTable struct {
	shards         []*dedupShard
	ttl            time.Duration
	perShardCap    int
	perShardSweeps int
}

// newDedupTable 创建一张总容量为 capacity 的分片去重表。
// sweepThreshold 是总条目达到多少后触发 TTL 清理（分摊到各分片）。
func newDedupTable(capacity int, ttl time.Duration, sweepThreshold int) *dedupTable {
	if capacity <= 0 {
		capacity = 1
	}
	if sweepThreshold <= 0 {
		sweepThreshold = capacity
	}
	perShardCap := (capacity + picoDedupShards - 1) / picoDedupShards
	perShardSweeps := (sweepThreshold + picoDedupShards - 1) / picoDedupShards
	if perShardSweeps <= 0 {
		perShardSweeps = 1
	}
	table := &dedupTable{
		shards:         make([]*dedupShard, picoDedupShards),
		ttl:            ttl,
		perShardCap:    perShardCap,
		perShardSweeps: perShardSweeps,
	}
	for i := range table.shards {
		table.shards[i] = &dedupShard{}
	}
	return table
}

// shardFor 按 FNV-1a 哈希把 key 映射到分片，保证同 key 恒落同一分片。
func (t *dedupTable) shardFor(key string) *dedupShard {
	var h uint64 = 14695981039346656037
	for i := 0; i < len(key); i++ {
		h ^= uint64(key[i])
		h *= 1099511628211
	}
	return t.shards[h%uint64(len(t.shards))]
}

// len 返回当前条目总数（用于测试与观测）。
func (t *dedupTable) len() int {
	if t == nil {
		return 0
	}
	total := 0
	for _, shard := range t.shards {
		shard.mu.Lock()
		total += len(shard.items)
		shard.mu.Unlock()
	}
	return total
}

// accept 登记 key：首次出现或已过期返回 true；未过期重复返回 false。
// 命中的重复项会刷新时间戳，避免长会话中仍活跃的条目被提前清理。
func (t *dedupTable) accept(key string) bool {
	if t == nil {
		return true
	}
	shard := t.shardFor(key)
	now := time.Now()
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if at, ok := shard.items[key]; ok && now.Sub(at) <= t.ttl {
		shard.items[key] = now
		shard.pushLocked(key, now)
		return false
	}
	t.insertLocked(shard, key, now)
	return true
}

// mark 登记 key（已发送去重表使用），重复登记会刷新时间戳。
func (t *dedupTable) mark(key string) {
	if t == nil {
		return
	}
	shard := t.shardFor(key)
	now := time.Now()
	shard.mu.Lock()
	defer shard.mu.Unlock()
	if _, ok := shard.items[key]; ok {
		shard.items[key] = now
		shard.pushLocked(key, now)
		return
	}
	t.insertLocked(shard, key, now)
}

// seen 判断 key 是否在有效期内（不插入、不刷新）。
func (t *dedupTable) seen(key string) bool {
	if t == nil {
		return false
	}
	shard := t.shardFor(key)
	shard.mu.Lock()
	defer shard.mu.Unlock()
	at, ok := shard.items[key]
	return ok && time.Since(at) <= t.ttl
}

// delete 删除 key（入站 publish 失败时回滚去重记录）。
func (t *dedupTable) delete(key string) {
	if t == nil {
		return
	}
	shard := t.shardFor(key)
	shard.mu.Lock()
	delete(shard.items, key)
	shard.mu.Unlock()
}

// insertLocked 在分片内插入新条目，必要时清理过期项并淘汰最旧项。
func (t *dedupTable) insertLocked(shard *dedupShard, key string, now time.Time) {
	if shard.items == nil {
		shard.items = make(map[string]time.Time, t.perShardCap)
	}
	if shard.ring == nil {
		shard.ring = make([]dedupRingEntry, t.perShardCap)
	}
	if len(shard.items) >= t.perShardSweeps {
		t.sweepExpiredLocked(shard, now)
	}
	for len(shard.items) >= t.perShardCap {
		if !shard.evictOldestLocked() {
			break
		}
	}
	shard.items[key] = now
	shard.pushLocked(key, now)
}

// sweepExpiredLocked 删除分片内已过期条目。分片容量有界（几百~一千条），
// 且只在达到阈值时触发，属于摊销成本。
func (t *dedupTable) sweepExpiredLocked(shard *dedupShard, now time.Time) {
	for key, at := range shard.items {
		if now.Sub(at) > t.ttl {
			delete(shard.items, key)
		}
	}
}

// evictOldestLocked 从 FIFO 环头部淘汰最旧的有效条目。
// 陈旧环记录（key 已删除或时间戳已刷新）直接跳过，因此每条记录最多被处理一次。
func (s *dedupShard) evictOldestLocked() bool {
	for s.count > 0 {
		entry := s.ring[s.head]
		s.ring[s.head] = dedupRingEntry{}
		s.head = (s.head + 1) % len(s.ring)
		s.count--
		if at, ok := s.items[entry.key]; ok && at.Equal(entry.at) {
			delete(s.items, entry.key)
			return true
		}
	}
	return false
}

// pushLocked 把插入记录追加到 FIFO 环；环满时先腾出一个槽位再写入，
// 保证"每个在 map 中的 key 至少有一条对应记录"这一不变量。
func (s *dedupShard) pushLocked(key string, at time.Time) {
	for s.count >= len(s.ring) {
		if !s.evictOldestLocked() {
			break
		}
	}
	if s.count >= len(s.ring) {
		return
	}
	tail := (s.head + s.count) % len(s.ring)
	s.ring[tail] = dedupRingEntry{key: key, at: at}
	s.count++
}
