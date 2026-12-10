package memory

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"sort"
	"testing"
	"time"

	"github.com/rlds/chagent/pkg/memorywrite"
)

// T-CONC-05：lockSessionPair 必须按分片索引升序加锁，而不是按会话键字符串排序。
// 本用例直接断言 sessionPairLocks 的返回顺序，并确保测试数据里存在
// “字符串序与分片序不一致”的键对（旧实现正是在这种键对下交叉死锁）。
func TestSessionPairLocks_SortsByShardIndex(t *testing.T) {
	store := newTestStore(t)

	checked := 0
	divergent := 0
	for i := 0; i < 5000; i++ {
		keyA := fmt.Sprintf("session-%05d", i)
		keyB := fmt.Sprintf("session-%05d", i+1)
		indexA, indexB := store.shardIndex(keyA), store.shardIndex(keyB)

		first, second, single := store.sessionPairLocks(keyA, keyB)
		if single {
			if indexA != indexB {
				t.Fatalf("single=true 但分片不同：%s=%d %s=%d", keyA, indexA, keyB, indexB)
			}
			if first != &store.locks[indexA] {
				t.Fatalf("%s/%s 同分片应只返回 locks[%d]", keyA, keyB, indexA)
			}
			if second != nil {
				t.Fatalf("%s/%s 同分片时 second 应为 nil", keyA, keyB)
			}
			continue
		}

		low, high := indexA, indexB
		if low > high {
			low, high = high, low
		}
		if first != &store.locks[low] {
			t.Fatalf("%s(shard=%d)/%s(shard=%d) 第一把锁应为最小分片 locks[%d]",
				keyA, indexA, keyB, indexB, low)
		}
		if second != &store.locks[high] {
			t.Fatalf("%s(shard=%d)/%s(shard=%d) 第二把锁应为最大分片 locks[%d]",
				keyA, indexA, keyB, indexB, high)
		}

		checked++
		// 字符串序（keyA < keyB）与分片序（indexA < indexB）不一致的键对，
		// 是旧实现按字符串排序时会与反向键对交叉死锁的输入。
		// 旧实现在此处会先取 locks[indexA]（字符串较小者的分片），
		// 与上面"第一把锁必须是 locks[low]"的断言冲突 —— 即本用例在修复前失败。
		if indexA > indexB {
			divergent++
		}
	}

	if checked == 0 {
		t.Fatal("没有生成分片不同的键对，用例无效")
	}
	if divergent == 0 {
		t.Fatal("未找到字符串序与分片序不一致的键对，无法覆盖 T-CONC-05 原缺陷")
	}
}

// findCrossingShardPairs 构造两个分片交叉的键对：
//
//	keyA（分片 X）< keyB（分片 Y）  作为第一对（字符串序 X→Y）
//	keyC（分片 X）> keyD（分片 Y）  作为第二对（字符串序 Y→X）
//
// 旧实现按字符串序加锁，因此两对会以相反的分片顺序获取 X/Y 两把锁，
// 并发执行时可互相等待形成死锁；新实现按分片索引排序后两对顺序一致。
func findCrossingShardPairs(t *testing.T, store *JSONLStore) (keyA, keyB, keyC, keyD string) {
	t.Helper()
	buckets := make(map[int][]string)
	for i := 0; i < 4000; i++ {
		key := fmt.Sprintf("session-%05d", i)
		index := store.shardIndex(key)
		if len(buckets[index]) < 8 {
			buckets[index] = append(buckets[index], key)
		}
	}
	shards := make([]int, 0, len(buckets))
	for index, keys := range buckets {
		if len(keys) >= 2 {
			shards = append(shards, index)
		}
	}
	sort.Ints(shards)
	for _, shardX := range shards {
		keysX := buckets[shardX] // 生成为递增键，切片保持升序
		for _, shardY := range shards {
			if shardX == shardY {
				continue
			}
			keysY := buckets[shardY]
			candidateA := keysX[0]
			candidateC := keysX[len(keysX)-1]
			candidateD := keysY[0]
			candidateB := keysY[len(keysY)-1]
			if candidateA < candidateB && candidateC > candidateD {
				if store.shardIndex(candidateA) != store.shardIndex(candidateC) ||
					store.shardIndex(candidateB) != store.shardIndex(candidateD) {
					t.Fatalf("分片构造错误：A=%s C=%s B=%s D=%s", candidateA, candidateC, candidateB, candidateD)
				}
				return candidateA, candidateB, candidateC, candidateD
			}
		}
	}
	t.Fatal("未找到分片交叉、字符串序相反的键对")
	return "", "", "", ""
}

// T-CONC-05 死锁检测：并发 PromoteAliasHistory 使用两对分片交叉的键对，
// 在超时时间内必须全部完成。旧实现（按字符串排序）在 -race 下重复执行
// 会交叉死锁；新实现按分片索引排序，不会死锁。
func TestPromoteAliasHistory_ConcurrentCrossingShardPairsNoDeadlock(t *testing.T) {
	store := newTestStore(t)
	keyA, keyB, keyC, keyD := findCrossingShardPairs(t, store)

	scope := json.RawMessage(`{"channel":"test","chat_id":"lock-order"}`)
	seedAlias := func(alias string) {
		for i := 0; i < 40; i++ {
			if err := store.AddMessage(context.Background(), alias, "user", fmt.Sprintf("alias-%s-msg-%03d", alias, i)); err != nil {
				t.Fatalf("seed alias %s: %v", alias, err)
			}
		}
	}
	seedAlias(keyB)
	seedAlias(keyD)

	const iterations = 40
	runPair := func(canonical, alias string, done chan<- error) {
		for i := 0; i < iterations; i++ {
			// 清空规范会话，让每一轮都真正执行一次 alias 提升（写 JSONL + meta）。
			_ = os.Remove(store.jsonlPath(canonical))
			_ = os.Remove(store.metaPath(canonical))
			promoted, err := store.PromoteAliasHistory(context.Background(), canonical, scope, []string{alias})
			if err != nil {
				done <- fmt.Errorf("promote %s <- %s iteration %d: %w", canonical, alias, i, err)
				return
			}
			if !promoted {
				done <- fmt.Errorf("promote %s <- %s iteration %d: 未提升（预期 true）", canonical, alias, i)
				return
			}
		}
		done <- nil
	}

	done := make(chan error, 2)
	go runPair(keyA, keyB, done)
	go runPair(keyC, keyD, done)

	for completed := 0; completed < 2; completed++ {
		select {
		case err := <-done:
			if err != nil {
				t.Fatalf("并发 PromoteAliasHistory 失败：%v", err)
			}
		case <-time.After(60 * time.Second):
			t.Fatalf("并发 PromoteAliasHistory 超时（疑似分片锁交叉死锁）；键对 A=%s/%s shard=%d/%d，C=%s/%s shard=%d/%d",
				keyA, keyB, store.shardIndex(keyA), store.shardIndex(keyB),
				keyC, keyD, store.shardIndex(keyC), store.shardIndex(keyD))
		}
	}
}

// T-CONC-01 锁序断言（一）：持有会话分片锁时，memory 写入不得等待该锁。
// 若未来有人在 memory 写锁内反向获取会话分片锁，本用例会超时失败。
func TestLockOrder_MemoryWriteDoesNotNeedSessionShardLock(t *testing.T) {
	store := newTestStore(t)
	workspace := t.TempDir()

	shardLock := store.sessionLock("session:lock-order:holder")
	shardLock.Lock()
	defer shardLock.Unlock()

	done := make(chan error, 1)
	go func() {
		done <- memorywrite.Append(workspace, "memory/topics/lock-order.md", "ok\n",
			memorywrite.Options{LockTimeout: 2 * time.Second})
	}()

	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("持有会话分片锁时 memory 写入失败：%v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("memory 写入在等待会话分片锁：锁序被反向嵌套（memory 锁内不得再取会话分片锁）")
	}
}

// T-CONC-01 锁序断言（二）：持有 memory 写锁时，会话存储操作不得等待 memory 锁。
func TestLockOrder_SessionOpsDoNotNeedMemoryLock(t *testing.T) {
	store := newTestStore(t)
	workspace := t.TempDir()

	locked := make(chan struct{})
	release := make(chan struct{})
	updateDone := make(chan error, 1)
	go func() {
		updateDone <- memorywrite.Update(workspace, "memory/topics/lock-order.md", func(current []byte) ([]byte, error) {
			close(locked)
			<-release
			return []byte("updated"), nil
		}, memorywrite.Options{LockTimeout: 2 * time.Second})
	}()
	<-locked

	sessionDone := make(chan error, 1)
	go func() {
		sessionDone <- store.AddMessage(context.Background(), "session:lock-order:2", "user", "hello")
	}()

	select {
	case err := <-sessionDone:
		if err != nil {
			t.Fatalf("持有 memory 写锁时会话写入失败：%v", err)
		}
	case <-time.After(15 * time.Second):
		t.Fatal("会话存储在等待 memory 写锁：锁序被反向嵌套（会话分片锁内不得再取 memory 锁）")
	}

	close(release)
	if err := <-updateDone; err != nil {
		t.Fatalf("memory Update 失败：%v", err)
	}
}
