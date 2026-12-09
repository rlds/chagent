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
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/rlds/chagent/pkg/fileutil"
)

const (
	memoryIndexFile    = "MEMORY.md"
	memoryTopicsDir    = "topics"
	memoryExperiences  = "experiences"
	memoryIndexMax     = 8 * 1024
	memoryFactMax      = 32 * 1024
	memoryDailyMax     = 64 * 1024
	memoryInjectMax    = 10 * 1024
	memoryIndexInject  = 4 * 1024
	memoryRecentInject = 2 * 1024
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
	v2         bool

	searchCount    atomic.Int64
	searchHits     atomic.Int64
	editCount      atomic.Int64
	editConflicts  atomic.Int64
	secretRejected atomic.Int64
	injectedBytes  atomic.Int64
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
		v2:         memoryV2EnabledFromEnv(),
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
	}
}

func (ms *MemoryStore) V2Enabled() bool { return ms == nil || ms.v2 }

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
func (ms *MemoryStore) LoadIndex() string {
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
func (ms *MemoryStore) ListFacts() ([]MemoryFact, error) {
	var facts []MemoryFact
	for _, dir := range []string{ms.topicsDir, ms.expDir} {
		entries, err := os.ReadDir(dir)
		if err != nil {
			continue
		}
		for _, entry := range entries {
			if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".md") {
				continue
			}
			path := filepath.Join(dir, entry.Name())
			data, err := os.ReadFile(path)
			if err != nil {
				continue
			}
			fact := parseMemoryFact(path, data, entry.Name())
			facts = append(facts, fact)
		}
	}
	sort.Slice(facts, func(i, j int) bool {
		if facts[i].Type != facts[j].Type {
			return facts[i].Type < facts[j].Type
		}
		return facts[i].Title < facts[j].Title
	})
	return facts, nil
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
func (ms *MemoryStore) GetMemoryContext() string {
	if ms != nil && !ms.v2 {
		// 灰度回滚：CHAGENT_MEMORY_V2=0 时恢复旧行为（全文 + 最近 3 天）。
		longTerm := ms.ReadLongTerm()
		recent := ms.GetRecentDailyNotes(3)
		if longTerm == "" && recent == "" {
			return ""
		}
		var legacy strings.Builder
		if longTerm != "" {
			legacy.WriteString("## 长期记忆\n\n")
			legacy.WriteString(longTerm)
		}
		if recent != "" {
			if longTerm != "" {
				legacy.WriteString("\n\n---\n\n")
			}
			legacy.WriteString("## 最近日记\n\n")
			legacy.WriteString(recent)
		}
		result := legacy.String()
		ms.injectedBytes.Store(int64(len(result)))
		return result
	}
	index := truncateMemoryText(ms.LoadIndex(), memoryIndexInject)
	recent := truncateMemoryText(ms.GetRecentDailyNotes(1), memoryRecentInject)

	if strings.TrimSpace(index) == "" && strings.TrimSpace(recent) == "" {
		return ""
	}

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
	result := sb.String()
	if len(result) > memoryInjectMax {
		result = truncateMemoryText(result, memoryInjectMax)
	}
	ms.injectedBytes.Store(int64(len(result)))
	return result
}

func parseMemoryFact(path string, data []byte, filename string) MemoryFact {
	text := string(data)
	fact := MemoryFact{
		ID:        strings.TrimSuffix(filename, ".md"),
		Type:      "project",
		Scope:     "project",
		Path:      relativeMemoryPath(path),
		CreatedAt: time.Now().Format("2006-01-02"),
		UpdatedAt: time.Now().Format("2006-01-02"),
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
	if ms != nil && !ms.v2 {
		return ""
	}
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

func memoryV2EnabledFromEnv() bool {
	switch strings.ToLower(strings.TrimSpace(os.Getenv("CHAGENT_MEMORY_V2"))) {
	case "0", "false", "off", "no":
		return false
	default:
		return true
	}
}
