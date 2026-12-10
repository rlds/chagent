// Chagent - 超轻量级个人 AI agent
// 灵感来自并基于 nanobot：https://github.com/HKUDS/nanobot
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package agent

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rlds/chagent/pkg/fileutil"
	"github.com/rlds/chagent/pkg/memorywrite"
)

const (
	// memory 文件体积/名称上限统一由 pkg/memorywrite 护栏定义，避免两处漂移。
	memoryIndexFile    = memorywrite.IndexFile
	memoryTopicsDir    = "topics"
	memoryExperiences  = "experiences"
	memoryIndexMax     = memorywrite.IndexMaxBytes
	memoryFactMax      = memorywrite.FactMaxBytes
	memoryDailyMax     = 64 * 1024
	memoryInjectMax    = 10 * 1024
	memoryIndexInject  = 4 * 1024
	memoryRecentInject = 2 * 1024

	// DefaultMemoryInjectMaxTokens 是记忆注入 token 预算的常量上限
	// （配置项记忆注入上限接线前使用）。实际预算为
	// min(该上限, 8%×(ContextWindow - MaxTokens))，见 SetInjectBudget。
	DefaultMemoryInjectMaxTokens = 4096

	// memoryInjectBudgetPercent 是自适应注入预算占有效上下文窗口的百分比。
	memoryInjectBudgetPercent = 8
)

// MemoryFact 是一条可检索的长期事实。
type MemoryFact struct {
	ID         string   `json:"id"`
	Type       string   `json:"type"`
	Scope      string   `json:"scope"`
	Title      string   `json:"title"`
	Content    string   `json:"content,omitempty"`
	Source     string   `json:"source,omitempty"`
	Confidence string   `json:"confidence,omitempty"`
	Tags       []string `json:"tags,omitempty"`
	CreatedAt  string   `json:"created_at,omitempty"`
	UpdatedAt  string   `json:"updated_at,omitempty"`
	Path       string   `json:"path,omitempty"`
}

// MemoryStore 管理 agent 的持久记忆。
// - 索引：memory/MEMORY.md
// - 事实：memory/topics/*.md、memory/experiences/*.md
// - 日记：memory/YYYYMM/YYYYMMDD.md（append-only）
type MemoryStore struct {
	workspace  string
	memoryDir  string
	memoryFile string
	topicsDir  string
	expDir     string

	searchCount    atomic.Int64
	searchHits     atomic.Int64
	editCount      atomic.Int64
	editConflicts  atomic.Int64
	secretRejected atomic.Int64
	injectedBytes  atomic.Int64

	// --- T-MEM-03：索引脏标记 + 去抖惰性重建 ---
	// memory_edit/add_fact 成功写入事实后只置脏（毫秒级、不读盘、不做 LLM）；
	// 下一次读取路径若脏且去抖窗口已过才重建 MEMORY.md。
	indexMu       sync.Mutex
	indexDirty    atomic.Bool
	indexDirtyAt  atomic.Int64 // unix nano；0 表示从未置脏
	indexAttempt  atomic.Int64 // 上次重建尝试的 unix nano
	indexRebuilds atomic.Int64
	indexFailures atomic.Int64
	indexDebounce time.Duration // 0 表示使用 memoryIndexRebuildDebounce

	// --- T-MEM-04：事实 / 相关上下文内存缓存（mtime 签名失效、并发安全）---
	factsMu        sync.Mutex
	factsCache     []MemoryFact
	factsCacheSig  string
	factReads      atomic.Int64
	factCacheLoads atomic.Int64
	factsHookMu    sync.RWMutex
	factsReadHook  func(path string) ([]byte, error) // 测试可注入的读函数（nil = os.ReadFile）
	relevantMu     sync.Mutex
	relevantCache  map[string]memoryRelevantCacheEntry
	addFactMu      sync.Mutex // add_fact 的进程内 id 生成/写入串行化
	injectBudgetMu sync.RWMutex
	// 0 值表示未接线：注入预算退化为 DefaultMemoryInjectMaxTokens。
	contextWindow   int
	maxOutputTokens int
	injectMaxTokens int
}

// NewMemoryStore 使用给定工作区创建 MemoryStore，并确保目录存在。
func NewMemoryStore(workspace string) *MemoryStore {
	memoryDir := filepath.Join(workspace, "memory")
	ms := &MemoryStore{
		workspace:  workspace,
		memoryDir:  memoryDir,
		memoryFile: filepath.Join(memoryDir, memoryIndexFile),
		topicsDir:  filepath.Join(memoryDir, memoryTopicsDir),
		expDir:     filepath.Join(memoryDir, memoryExperiences),
	}
	_ = os.MkdirAll(ms.topicsDir, 0o755)
	_ = os.MkdirAll(ms.expDir, 0o755)
	return ms
}

// MemoryStats 是记忆子系统的轻量运行指标。
type MemoryStats struct {
	SearchCount    int64 `json:"search_count"`
	SearchHits     int64 `json:"search_hits"`
	EditCount      int64 `json:"edit_count"`
	EditConflicts  int64 `json:"edit_conflicts"`
	SecretRejected int64 `json:"secret_rejected"`
	InjectedBytes  int64 `json:"injected_bytes"`
	IndexRebuilds  int64 `json:"index_rebuilds"`
	IndexFailures  int64 `json:"index_failures"`
	FactCacheReads int64 `json:"fact_cache_reads"`
	FactCacheLoads int64 `json:"fact_cache_loads"`
}

func (ms *MemoryStore) Stats() MemoryStats {
	if ms == nil {
		return MemoryStats{}
	}
	return MemoryStats{
		SearchCount:    ms.searchCount.Load(),
		SearchHits:     ms.searchHits.Load(),
		EditCount:      ms.editCount.Load(),
		EditConflicts:  ms.editConflicts.Load(),
		SecretRejected: ms.secretRejected.Load(),
		InjectedBytes:  ms.injectedBytes.Load(),
		IndexRebuilds:  ms.indexRebuilds.Load(),
		IndexFailures:  ms.indexFailures.Load(),
		FactCacheReads: ms.factReads.Load(),
		FactCacheLoads: ms.factCacheLoads.Load(),
	}
}

func (ms *MemoryStore) IndexPath() string      { return ms.memoryFile }
func (ms *MemoryStore) TopicsDir() string      { return ms.topicsDir }
func (ms *MemoryStore) ExperiencesDir() string { return ms.expDir }
func (ms *MemoryStore) MemoryDir() string      { return ms.memoryDir }

// getTodayFile 返回今天每日笔记路径。
func (ms *MemoryStore) getTodayFile() string {
	today := time.Now().Format("20060102")
	monthDir := today[:6]
	return filepath.Join(ms.memoryDir, monthDir, today+".md")
}

// ReadLongTerm 读取长期记忆索引。
func (ms *MemoryStore) ReadLongTerm() string {
	if data, err := os.ReadFile(ms.memoryFile); err == nil {
		return string(data)
	}
	return ""
}

// WriteLongTerm 原子写入长期记忆索引。
func (ms *MemoryStore) WriteLongTerm(content string) error {
	if len(content) > memoryIndexMax {
		content = truncateMemoryText(content, memoryIndexMax)
	}
	return fileutil.WriteFileAtomic(ms.memoryFile, []byte(content), 0o600)
}

// ReadToday 读取今天每日笔记。
func (ms *MemoryStore) ReadToday() string {
	if data, err := os.ReadFile(ms.getTodayFile()); err == nil {
		return string(data)
	}
	return ""
}

// AppendToday 追加今天的每日笔记；保留 append-only 语义。
func (ms *MemoryStore) AppendToday(content string) error {
	todayFile := ms.getTodayFile()
	if err := os.MkdirAll(filepath.Dir(todayFile), 0o755); err != nil {
		return err
	}

	existing := ""
	if data, err := os.ReadFile(todayFile); err == nil {
		existing = string(data)
	}

	var newContent string
	if existing == "" {
		newContent = fmt.Sprintf("# %s\n\n%s", time.Now().Format("2006-01-02"), content)
	} else {
		newContent = existing + "\n" + content
	}
	if len(newContent) > memoryDailyMax {
		newContent = truncateMemoryText(newContent, memoryDailyMax)
	}
	return fileutil.WriteFileAtomic(todayFile, []byte(newContent), 0o600)
}

// GetRecentDailyNotes 返回最近 N 天日记，使用分隔符连接。
func (ms *MemoryStore) GetRecentDailyNotes(days int) string {
	var sb strings.Builder
	first := true
	for i := 0; i < days; i++ {
		date := time.Now().AddDate(0, 0, -i)
		dateStr := date.Format("20060102")
		monthDir := dateStr[:6]
		filePath := filepath.Join(ms.memoryDir, monthDir, dateStr+".md")
		data, err := os.ReadFile(filePath)
		if err != nil {
			continue
		}
		if !first {
			sb.WriteString("\n\n---\n\n")
		}
		sb.Write(data)
		first = false
	}
	return sb.String()
}

// LoadIndex 读取索引；不存在时从事实文件生成最小索引。
// 读取路径是 T-MEM-03 的惰性重建入口：脏且去抖窗口已过时先重建 MEMORY.md。
func (ms *MemoryStore) LoadIndex() string {
	ms.maybeRebuildIndex()
	index := ms.ReadLongTerm()
	if strings.TrimSpace(index) != "" {
		return index
	}
	facts, err := ms.ListFacts()
	if err != nil || len(facts) == 0 {
		return ""
	}
	return ms.BuildIndex(facts)
}

// BuildIndex 从事实列表生成索引文本。
func (ms *MemoryStore) BuildIndex(facts []MemoryFact) string {
	var sb strings.Builder
	sb.WriteString("# Chagent Memory Index\n\n")
	for _, kind := range []string{"user", "feedback", "project", "reference"} {
		var lines []string
		for _, f := range facts {
			if f.Type != kind {
				continue
			}
			title := f.Title
			if title == "" {
				title = f.ID
			}
			lines = append(lines, fmt.Sprintf("- [%s](%s) — %s", title, f.Path, firstLine(f.Content)))
		}
		if len(lines) == 0 {
			continue
		}
		sb.WriteString("## " + strings.Title(kind) + "\n\n")
		sb.WriteString(strings.Join(lines, "\n"))
		sb.WriteString("\n\n")
	}
	return sb.String()
}

// ListFacts 读取 topics 与 experiences 下的事实文件。
// 读取结果按目录 mtime/大小签名做内存缓存（T-MEM-04）：签名不变时不读文件内容。
func (ms *MemoryStore) ListFacts() ([]MemoryFact, error) {
	return ms.listFactsCached()
}

// ReadFact 按 id 读取事实。
func (ms *MemoryStore) ReadFact(id string) (MemoryFact, bool) {
	facts, err := ms.ListFacts()
	if err != nil {
		return MemoryFact{}, false
	}
	for _, f := range facts {
		if f.ID == id {
			return f, true
		}
	}
	return MemoryFact{}, false
}

// Search 按 query、tags、type 检索事实；不依赖 embedding。
func (ms *MemoryStore) Search(query string, tags []string, typ string, limit int) []MemoryFact {
	ms.searchCount.Add(1)
	facts, err := ms.ListFacts()
	if err != nil {
		return nil
	}
	query = strings.ToLower(strings.TrimSpace(query))
	tokens := memoryQueryTokens(query)
	type scored struct {
		fact  MemoryFact
		score int
	}
	var results []scored
	for _, f := range facts {
		if typ != "" && f.Type != typ {
			continue
		}
		score := 0
		title := strings.ToLower(f.Title)
		content := strings.ToLower(f.Content)
		if query == "" {
			score = 1
		}
		for _, token := range tokens {
			if strings.Contains(title, token) {
				score += 8
			}
			if strings.Contains(content, token) {
				score += 4
			}
		}
		for _, want := range tags {
			for _, got := range f.Tags {
				if strings.EqualFold(want, got) {
					score += 6
				}
			}
		}
		if score > 0 {
			results = append(results, scored{fact: f, score: score})
		}
	}
	sort.Slice(results, func(i, j int) bool {
		if results[i].score != results[j].score {
			return results[i].score > results[j].score
		}
		return results[i].fact.Title < results[j].fact.Title
	})
	if limit <= 0 || limit > len(results) {
		limit = len(results)
	}
	out := make([]MemoryFact, 0, limit)
	for _, r := range results[:limit] {
		out = append(out, r.fact)
	}
	ms.searchHits.Add(int64(len(out)))
	return out
}

// GetMemoryContext 返回供 prompt 使用的记忆上下文。
// 不再注入全文：索引有预算，事实按需由 memory_search 获取。
// T-MEM-04：记忆索引+今日日记改为持久上下文消息注入（不再进静态 system prompt），
// 注入总 token 受 min(配置/常量上限, 8%×(ContextWindow-MaxTokens)) 约束，
// 超预算时输出"已省略"提示而不是静默截断。
func (ms *MemoryStore) GetMemoryContext() string {
	return ms.renderMemoryContext()
}

func parseMemoryFact(path string, data []byte, filename string, modTime time.Time) MemoryFact {
	text := string(data)
	fact := MemoryFact{
		ID:         strings.TrimSuffix(filename, ".md"),
		Type:       "project",
		Scope:      "project",
		Confidence: "medium",
		Path:       relativeMemoryPath(path),
		CreatedAt:  time.Now().Format("2006-01-02"),
		UpdatedAt:  time.Now().Format("2006-01-02"),
	}
	if !modTime.IsZero() {
		// 文件 mtime 比 "今天" 更能代表事实的实际更新时间；
		// frontmatter 显式给出 updated_at 时仍以 frontmatter 为准。
		fact.CreatedAt = modTime.Format("2006-01-02")
		fact.UpdatedAt = modTime.Format("2006-01-02")
	}
	if strings.HasPrefix(text, "---") {
		parts := strings.SplitN(text, "---", 3)
		if len(parts) >= 3 {
			front := parts[1]
			body := parts[2]
			for _, line := range strings.Split(front, "\n") {
				line = strings.TrimSpace(line)
				key, val, ok := strings.Cut(line, ":")
				if !ok {
					continue
				}
				key = strings.ToLower(strings.TrimSpace(key))
				val = strings.Trim(strings.TrimSpace(val), `"`)
				switch key {
				case "id":
					fact.ID = val
				case "type":
					fact.Type = val
				case "scope":
					fact.Scope = val
				case "title":
					fact.Title = val
				case "source":
					fact.Source = val
				case "confidence":
					fact.Confidence = val
				case "created_at":
					fact.CreatedAt = val
				case "updated_at":
					fact.UpdatedAt = val
				case "tags":
					fact.Tags = parseTags(val)
				}
			}
			text = strings.TrimSpace(body)
		}
	}
	if fact.Title == "" {
		for _, line := range strings.Split(text, "\n") {
			if strings.HasPrefix(line, "# ") {
				fact.Title = strings.TrimSpace(strings.TrimPrefix(line, "# "))
				break
			}
		}
	}
	if fact.Title == "" {
		fact.Title = fact.ID
	}
	fact.Content = strings.TrimSpace(text)
	return fact
}

func parseTags(value string) []string {
	value = strings.Trim(value, "[]")
	var tags []string
	for _, t := range strings.Split(value, ",") {
		t = strings.TrimSpace(strings.Trim(t, `"`))
		if t != "" {
			tags = append(tags, t)
		}
	}
	return tags
}

func relativeMemoryPath(path string) string {
	idx := strings.Index(path, "memory/")
	if idx < 0 {
		return path
	}
	return path[idx:]
}

func truncateMemoryText(s string, max int) string {
	if max <= 0 || len(s) <= max {
		return s
	}
	const suffix = "\n\n[truncated]"
	if max <= len(suffix) {
		return s[:max]
	}
	return s[:max-len(suffix)] + suffix
}

func firstLine(s string) string {
	s = strings.TrimSpace(s)
	if s == "" {
		return ""
	}
	line := strings.SplitN(s, "\n", 2)[0]
	if len(line) > 120 {
		line = line[:120] + "..."
	}
	return line
}

// memoryQueryTokens 将用户/任务文本切成可检索 token。
// 中文短语额外生成 2-rune bigram，避免整句无法命中。
func memoryQueryTokens(query string) []string {
	query = strings.ToLower(strings.TrimSpace(query))
	if query == "" {
		return nil
	}
	parts := strings.FieldsFunc(query, func(r rune) bool {
		return !(unicode.IsLetter(r) || unicode.IsDigit(r))
	})
	seen := map[string]struct{}{}
	out := make([]string, 0, len(parts)*2)
	add := func(token string) {
		token = strings.TrimSpace(token)
		if utf8.RuneCountInString(token) < 2 {
			return
		}
		if _, ok := seen[token]; ok {
			return
		}
		seen[token] = struct{}{}
		out = append(out, token)
	}
	for _, part := range parts {
		add(part)
		runes := []rune(part)
		if len(runes) > 4 && containsCJK(runes) {
			for i := 0; i+1 < len(runes) && len(out) < 64; i++ {
				add(string(runes[i : i+2]))
			}
		}
	}
	if len(out) > 64 {
		out = out[:64]
	}
	return out
}

func containsCJK(runes []rune) bool {
	for _, r := range runes {
		if unicode.Is(unicode.Han, r) {
			return true
		}
	}
	return false
}

// RelevantContext 为当前 user/task 返回按需注入的相关事实摘要。
// 它不是 memory_search 的替代，而是让常见任务无需额外 tool 调用即可看到
// 最相关的少量事实；总字节由调用方预算限制。
func (ms *MemoryStore) RelevantContext(query string, limit, maxBytes int) string {
	if strings.TrimSpace(query) == "" || limit <= 0 {
		return ""
	}
	key := fmt.Sprintf("%s\x00%d\x00%d", strings.TrimSpace(query), limit, maxBytes)
	sig := ms.factsCacheSignature()
	if text, ok := ms.relevantContextCacheLookup(key, sig); ok {
		return text
	}
	text := ms.searchRelevantContext(query, limit, maxBytes)
	ms.relevantContextCacheStore(key, sig, text)
	return text
}
