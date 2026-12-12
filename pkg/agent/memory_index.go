// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/logger"
	"github.com/rlds/chagent/pkg/providers"
	"github.com/rlds/chagent/pkg/tokenizer"
)

// 本文件实现 T-MEM-03（索引脏标记 + 去抖惰性重建）与 T-MEM-04 中
// 记忆侧的部分（事实/相关上下文读缓存、自适应注入预算、已省略提示）。
//
// 设计约束：
//   - 写路径只置脏（MarkIndexDirty）：不读盘、不写盘、不做 LLM、不阻塞工具调用；
//   - 读路径（GetMemoryContext/LoadIndex）若脏且去抖窗口已过才重建索引；
//   - 重建失败只告警并保留旧索引，不得让读取路径失败；
//   - 缓存以文件 mtime 签名失效，并发安全；命中缓存时不读文件内容。

const (
	// memoryIndexRebuildDebounce 是索引重建的去抖窗口：连续写入只会在
	// 最后一次置脏后的该窗口结束时触发一次重建。
	memoryIndexRebuildDebounce = 200 * time.Millisecond

	// memoryIndexGeneratedHeader 是确定性索引的标题；重建时用于区分
	// "自动生成的索引" 与 "旧版手工 MEMORY.md"，避免静默覆盖人工内容。
	memoryIndexGeneratedHeader = "# Chagent Memory Index"

	// memoryOmissionHint 是注入预算触发省略时的模型可见提示（T-MEM-04）。
	memoryOmissionHint = "[memory] 已省略 %s；使用 memory_search 获取更多。"

	// memoryTruncateMarker 与 truncateMemoryText 的截断标记保持一致。
	memoryTruncateMarker = "\n\n[truncated]"

	// memoryRelevantCacheMaxEntries 限制查询级缓存条目数，避免无界增长。
	memoryRelevantCacheMaxEntries = 64
)

// memoryRelevantCacheEntry 是 RelevantContext 的一次查询结果缓存。
type memoryRelevantCacheEntry struct {
	sig  string
	text string
}

// memoryFactEntry 是事实目录中一个 Markdown 文件的元数据快照。
// 它只包含路径/mtime/大小，用于缓存签名；命中缓存时无需读取文件内容。
type memoryFactEntry struct {
	path    string
	name    string
	modTime time.Time
	size    int64
}

// MarkIndexDirty 标记 MEMORY.md 索引需要重建。
//
// 这是写路径唯一的索引动作：只做两个原子写，不读盘、不写盘、不做 LLM，
// 因此可以由 memory_edit/add_fact 在工具调用内直接调用而不阻塞回合。
func (ms *MemoryStore) MarkIndexDirty() {
	if ms == nil {
		return
	}
	ms.indexDirtyAt.Store(time.Now().UnixNano())
	ms.indexDirty.Store(true)
}

// IndexDirty 报告索引当前是否处于待重建状态（诊断/测试用）。
func (ms *MemoryStore) IndexDirty() bool {
	if ms == nil {
		return false
	}
	return ms.indexDirty.Load()
}

// indexDebounceWindow 返回生效的去抖窗口。
func (ms *MemoryStore) indexDebounceWindow() time.Duration {
	if ms == nil || ms.indexDebounce <= 0 {
		return memoryIndexRebuildDebounce
	}
	return ms.indexDebounce
}

// maybeRebuildIndex 在索引脏且去抖窗口已过时重建索引。
// 返回 true 表示本次调用真正重建了索引。
//
// 去抖语义：写入后立即读取不会触发重建（保留旧索引）；当 dirty 时间与
// 上次重建尝试都早于窗口时，下一次读取触发一次重建。并发调用由
// indexMu 串行化并双重检查，因此同一批写入只会重建一次。
func (ms *MemoryStore) maybeRebuildIndex() bool {
	if ms == nil || !ms.indexDirty.Load() {
		return false
	}
	window := int64(ms.indexDebounceWindow())
	now := time.Now().UnixNano()
	if !ms.indexRebuildDue(now, window) {
		return false
	}

	ms.indexMu.Lock()
	defer ms.indexMu.Unlock()
	if !ms.indexDirty.Load() {
		return false
	}
	now = time.Now().UnixNano()
	if !ms.indexRebuildDue(now, window) {
		return false
	}
	ms.indexAttempt.Store(now)
	if err := ms.rebuildIndexLocked(); err != nil {
		ms.indexFailures.Add(1)
		logger.WarnCF("agent", "memory index rebuild failed; keeping previous index", map[string]any{
			"index_path": ms.memoryFile,
			"error":      err.Error(),
		})
		return false
	}
	return true
}

// indexRebuildDue 报告当前是否已越过去抖窗口（调用方需持有 indexMu 或仅做只读判断）。
func (ms *MemoryStore) indexRebuildDue(now, window int64) bool {
	dirtyAt := ms.indexDirtyAt.Load()
	if dirtyAt == 0 || now-dirtyAt < window {
		return false
	}
	if last := ms.indexAttempt.Load(); last != 0 && now-last < window {
		return false
	}
	return true
}

// RebuildIndexNow 忽略去抖窗口立即重建索引（维护调度器/测试用）。
// 仍然只在失败时返回错误并保留旧索引。
func (ms *MemoryStore) RebuildIndexNow() error {
	if ms == nil {
		return fmt.Errorf("memory store is nil")
	}
	ms.indexMu.Lock()
	defer ms.indexMu.Unlock()
	ms.indexAttempt.Store(time.Now().UnixNano())
	if err := ms.rebuildIndexLocked(); err != nil {
		ms.indexFailures.Add(1)
		return err
	}
	return nil
}

// rebuildIndexLocked 从事实文件生成并原子写入 MEMORY.md 索引。
// 调用方必须持有 indexMu。
//
// 安全性：
//   - 没有事实时不覆盖现有索引（避免把旧版手工 MEMORY.md 清空）；
//   - 现有索引不是自动生成格式（旧版手工内容）时，覆盖前先原子备份到
//     MEMORY.md.bak-<时间戳>，绝不静默丢失人工内容；
//   - 重建期间的并发置脏不会被清除（下一次读取会再重建一次）。
func (ms *MemoryStore) rebuildIndexLocked() error {
	snapshotDirtyAt := ms.indexDirtyAt.Load()

	facts, err := ms.ListFacts()
	if err != nil {
		return fmt.Errorf("list facts: %w", err)
	}
	if len(facts) == 0 {
		if strings.TrimSpace(ms.ReadLongTerm()) == "" {
			ms.indexDirty.Store(false)
			return nil
		}
		// 无事实文件：可能是尚未迁移的旧版手工索引，保留原内容不覆盖。
		ms.indexDirty.Store(false)
		logger.DebugCF("agent", "memory index rebuild skipped: no fact files", map[string]any{
			"index_path": ms.memoryFile,
		})
		return nil
	}

	index := ms.BuildIndex(facts)
	if err := ms.backupLegacyIndexLocked(); err != nil {
		return err
	}
	if err := ms.WriteLongTerm(index); err != nil {
		return fmt.Errorf("write index: %w", err)
	}
	ms.indexRebuilds.Add(1)
	if ms.indexDirtyAt.Load() == snapshotDirtyAt {
		ms.indexDirty.Store(false)
	}
	logger.DebugCF("agent", "memory index rebuilt", map[string]any{
		"facts": len(facts),
		"bytes": len(index),
	})
	return nil
}

// backupLegacyIndexLocked 在覆盖旧版手工 MEMORY.md 前做一次原子备份。
func (ms *MemoryStore) backupLegacyIndexLocked() error {
	existing := ms.ReadLongTerm()
	if strings.TrimSpace(existing) == "" {
		return nil
	}
	if strings.HasPrefix(strings.TrimSpace(existing), memoryIndexGeneratedHeader) {
		return nil
	}
	backup := fmt.Sprintf("%s.bak-%s", ms.memoryFile, time.Now().Format("20060102150405"))
	if err := os.WriteFile(backup, []byte(existing), 0o600); err != nil {
		return fmt.Errorf("backup legacy index: %w", err)
	}
	logger.WarnCF("agent", "legacy MEMORY.md backed up before index rebuild", map[string]any{
		"backup_path": backup,
	})
	return nil
}

// --- 事实缓存（T-MEM-04）---

// FactReadCount 返回事实文件内容读取次数；测试用它断言缓存命中不读盘。
func (ms *MemoryStore) FactReadCount() int64 {
	if ms == nil {
		return 0
	}
	return ms.factReads.Load()
}

// SetFactReadHook 注入事实文件读取函数（测试用；传 nil 恢复 os.ReadFile）。
func (ms *MemoryStore) SetFactReadHook(hook func(path string) ([]byte, error)) {
	if ms == nil {
		return
	}
	ms.factsHookMu.Lock()
	ms.factsReadHook = hook
	ms.factsHookMu.Unlock()
	// 读取 hook 变化后缓存内容可能不同，清空缓存避免串味。
	ms.factsMu.Lock()
	ms.invalidateFactsCacheLocked()
	ms.factsMu.Unlock()
}

// InvalidateFactsCache 清空事实/相关上下文缓存（测试或外部写入后显式使用）。
func (ms *MemoryStore) InvalidateFactsCache() {
	if ms == nil {
		return
	}
	ms.factsMu.Lock()
	defer ms.factsMu.Unlock()
	ms.invalidateFactsCacheLocked()
}

func (ms *MemoryStore) invalidateFactsCacheLocked() {
	ms.factsCache = nil
	ms.factsCacheSig = ""
	ms.relevantMu.Lock()
	ms.relevantCache = nil
	ms.relevantMu.Unlock()
}

// readFactFile 读取事实文件，并对读取次数计数（测试可注入 hook）。
func (ms *MemoryStore) readFactFile(path string) ([]byte, error) {
	ms.factReads.Add(1)
	ms.factsHookMu.RLock()
	hook := ms.factsReadHook
	ms.factsHookMu.RUnlock()
	if hook != nil {
		return hook(path)
	}
	return os.ReadFile(path)
}

// scanFactEntries 返回 topics/experiences 下 Markdown 文件的元数据快照。
// 与旧实现一致：单个目录不可读时跳过，不中断其余目录。
func (ms *MemoryStore) scanFactEntries() []memoryFactEntry {
	entries := make([]memoryFactEntry, 0, 16)
	for _, dir := range []string{ms.topicsDir, ms.expDir} {
		dirEntries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range dirEntries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			info, err := entry.Info()
			if err != nil {
				continue
			}
			entries = append(entries, memoryFactEntry{
				path:    path,
				name:    entry.Name(),
				modTime: info.ModTime(),
				size:    info.Size(),
			})
		}
	}
	return entries
}

// factEntriesSignature 生成事实文件快照的稳定签名（路径 + mtime + 大小）。
func factEntriesSignature(entries []memoryFactEntry) string {
	hasher := sha256.New()
	for _, entry := range entries {
		fmt.Fprintf(hasher, "%s\x00%d\x00%d\n", entry.path, entry.modTime.UnixNano(), entry.size)
	}
	return hex.EncodeToString(hasher.Sum(nil))
}

// listFactsCached 返回按签名缓存的事实列表；匹配时绝不读取文件内容。
func (ms *MemoryStore) listFactsCached() ([]MemoryFact, error) {
	ms.factsMu.Lock()
	defer ms.factsMu.Unlock()

	entries := ms.scanFactEntries()
	sig := factEntriesSignature(entries)
	if ms.factsCache != nil && ms.factsCacheSig == sig {
		return cloneMemoryFacts(ms.factsCache), nil
	}

	facts := make([]MemoryFact, 0, len(entries))
	for _, entry := range entries {
		data, err := ms.readFactFile(entry.path)
		if err != nil {
			continue
		}
		facts = append(facts, parseMemoryFact(entry.path, data, entry.name, entry.modTime))
	}
	sort.Slice(facts, func(i, j int) bool {
		if facts[i].Type != facts[j].Type {
			return facts[i].Type < facts[j].Type
		}
		return facts[i].Title < facts[j].Title
	})
	ms.factsCache = facts
	ms.factsCacheSig = sig
	ms.factCacheLoads.Add(1)
	return cloneMemoryFacts(facts), nil
}

func cloneMemoryFacts(facts []MemoryFact) []MemoryFact {
	if facts == nil {
		return nil
	}
	out := make([]MemoryFact, len(facts))
	copy(out, facts)
	return out
}

// --- 注入预算（T-MEM-04）---

// SetInjectBudget 配置记忆注入的自适应 token 预算参数。
//   - contextWindow: 模型上下文窗口（0 = 未知，退化为常量上限）；
//   - maxOutputTokens: 输出预留 max_tokens（<=0 视为 0）；
//   - maxInjectTokens: 配置/常量上限（<=0 使用 DefaultMemoryInjectMaxTokens）。
//
// 生效预算 = min(maxInjectTokens, 8%×(contextWindow-maxOutputTokens))。
// 由 Lead 在 agent 初始化时接线；未接线时只使用常量上限。
func (ms *MemoryStore) SetInjectBudget(contextWindow, maxOutputTokens, maxInjectTokens int) {
	if ms == nil {
		return
	}
	ms.injectBudgetMu.Lock()
	defer ms.injectBudgetMu.Unlock()
	ms.contextWindow = contextWindow
	ms.maxOutputTokens = maxOutputTokens
	ms.injectMaxTokens = maxInjectTokens
}

// InjectTokenBudget 返回生效的记忆注入 token 预算。
func (ms *MemoryStore) InjectTokenBudget() int {
	if ms == nil {
		return 0
	}
	ms.injectBudgetMu.RLock()
	window, maxOut, capTokens := ms.contextWindow, ms.maxOutputTokens, ms.injectMaxTokens
	ms.injectBudgetMu.RUnlock()
	if capTokens <= 0 {
		capTokens = DefaultMemoryInjectMaxTokens
	}
	if window > 0 && window > maxOut {
		ratio := (window - maxOut) * memoryInjectBudgetPercent / 100
		if ratio > 0 && ratio < capTokens {
			capTokens = ratio
		}
	}
	if capTokens <= 0 {
		capTokens = 1
	}
	return capTokens
}

// memoryContentTokens 用与上下文预算一致的估算器衡量模型可见记忆注入的 token。
func memoryContentTokens(content string) int {
	if content == "" {
		return 0
	}
	return tokenizer.EstimateMessageTokens(providers.Message{Role: "user", Content: content})
}

// memoryTextFits 报告文本的估算 token 是否在预算内。
func memoryTextFits(content string, maxTokens int) bool {
	return maxTokens > 0 && memoryContentTokens(content) <= maxTokens
}

// truncateMemoryTextToTokens 按 rune 边界把文本截断到 token 预算内，
// 并在末尾追加统一的截断标记。返回是否发生了截断。
func truncateMemoryTextToTokens(content string, maxTokens int) (string, bool) {
	if memoryTextFits(content, maxTokens) {
		return content, false
	}
	if maxTokens <= 0 {
		return "", true
	}
	runes := []rune(content)
	lo, hi := 0, len(runes)
	for lo < hi {
		mid := (lo + hi + 1) / 2
		candidate := string(runes[:mid]) + memoryTruncateMarker
		if memoryTextFits(candidate, maxTokens) {
			lo = mid
		} else {
			hi = mid - 1
		}
	}
	return string(runes[:lo]) + memoryTruncateMarker, true
}

// countIndexFactLines 统计索引中的事实条目数（"- [" 开头行）。
func countIndexFactLines(index string) int {
	count := 0
	for _, line := range strings.Split(index, "\n") {
		if strings.HasPrefix(strings.TrimSpace(line), "- [") {
			count++
		}
	}
	return count
}

// renderMemoryContext 渲染带自适应预算与"已省略"提示的记忆上下文。
func (ms *MemoryStore) renderMemoryContext() string {
	rawIndex := ms.LoadIndex()
	rawRecent := ms.GetRecentDailyNotes(1)

	index := truncateMemoryText(rawIndex, memoryIndexInject)
	recent := truncateMemoryText(rawRecent, memoryRecentInject)
	if strings.TrimSpace(index) == "" && strings.TrimSpace(recent) == "" {
		ms.injectedBytes.Store(0)
		return ""
	}

	omitted := countIndexFactLines(rawIndex) - countIndexFactLines(index)
	if omitted < 0 {
		omitted = 0
	}
	byteTruncated := len(index) < len(rawIndex) || len(recent) < len(rawRecent)

	var sb strings.Builder
	if index != "" {
		sb.WriteString("## 长期记忆索引\n\n")
		sb.WriteString(index)
	}
	if recent != "" {
		if index != "" {
			sb.WriteString("\n\n---\n\n")
		}
		sb.WriteString("## 最近日记\n\n")
		sb.WriteString(recent)
	}
	body := sb.String()

	budget := ms.InjectTokenBudget()
	hint := ""
	switch {
	case omitted > 0:
		hint = fmt.Sprintf(memoryOmissionHint, fmt.Sprintf("%d 条", omitted))
	case byteTruncated || !memoryTextFits(body, budget):
		hint = fmt.Sprintf(memoryOmissionHint, "部分内容")
	}

	var result string
	if hint == "" {
		result = body
	} else {
		// 为提示预留 token，再按预算截断正文；提示本身也计入总预算。
		hintTokens := memoryContentTokens("\n\n" + hint)
		bodyBudget := budget - hintTokens
		if bodyBudget < 0 {
			bodyBudget = 0
		}
		body, _ = truncateMemoryTextToTokens(body, bodyBudget)
		result = strings.TrimRight(body, "\n")
		if result != "" {
			result += "\n\n"
		}
		result += hint
		if !memoryTextFits(result, budget) {
			result, _ = truncateMemoryTextToTokens(result, budget)
		}
	}
	// 保留历史总量上限：token 预算之外再有 10 KiB 字节护栏，
	// 避免高 ASCII 占比内容在估算偏差下膨胀。
	if len(result) > memoryInjectMax {
		result = truncateMemoryText(result, memoryInjectMax)
	}
	ms.injectedBytes.Store(int64(len(result)))
	return result
}

// relevantContextCacheLookup 返回命中缓存的查询结果。
func (ms *MemoryStore) relevantContextCacheLookup(key, sig string) (string, bool) {
	ms.relevantMu.Lock()
	defer ms.relevantMu.Unlock()
	if ms.relevantCache == nil {
		return "", false
	}
	entry, ok := ms.relevantCache[key]
	if !ok || entry.sig != sig {
		return "", false
	}
	return entry.text, true
}

// relevantContextCacheStore 保存查询结果（有界）。
func (ms *MemoryStore) relevantContextCacheStore(key, sig, text string) {
	ms.relevantMu.Lock()
	defer ms.relevantMu.Unlock()
	if ms.relevantCache == nil || len(ms.relevantCache) >= memoryRelevantCacheMaxEntries {
		ms.relevantCache = make(map[string]memoryRelevantCacheEntry, memoryRelevantCacheMaxEntries)
	}
	ms.relevantCache[key] = memoryRelevantCacheEntry{sig: sig, text: text}
}

// factsCacheSignature 返回当前事实文件签名（供查询缓存失效判断）。
func (ms *MemoryStore) factsCacheSignature() string {
	return factEntriesSignature(ms.scanFactEntries())
}

// searchRelevantContext 执行一次查询并渲染相关事实摘要（无缓存）。
func (ms *MemoryStore) searchRelevantContext(query string, limit, maxBytes int) string {
	if strings.TrimSpace(query) == "" || limit <= 0 {
		return ""
	}
	facts := ms.Search(query, nil, "", limit)
	if len(facts) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, f := range facts {
		snippet := firstLine(f.Content)
		if len(snippet) > 400 {
			snippet = snippet[:400] + "..."
		}
		sb.WriteString(fmt.Sprintf("- [%s] %s\n  path: %s\n  updated: %s\n  %s\n", f.Type, f.Title, f.Path, f.UpdatedAt, snippet))
		if sb.Len() >= maxBytes {
			break
		}
	}
	return truncateMemoryText(sb.String(), maxBytes)
}
