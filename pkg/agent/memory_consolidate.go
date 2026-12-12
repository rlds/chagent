package agent

import (
	"os"
	"path/filepath"
	"sort"
	"strings"
)

// MemoryConsolidationResult 描述一次确定性记忆整理结果。
type MemoryConsolidationResult struct {
	Scanned int  `json:"scanned"`
	Kept    int  `json:"kept"`
	Removed int  `json:"removed"`
	DryRun  bool `json:"dry_run"`
}

// Consolidate 合并标题重复的事实文件，保留 updated_at 最新的一份，并重建索引。
// 这是确定性、可 dry-run 的维护操作；不调用模型，不在任务 turn 内自动执行。
func (ms *MemoryStore) Consolidate(dryRun bool) (MemoryConsolidationResult, error) {
	result := MemoryConsolidationResult{DryRun: dryRun}
	facts, err := ms.ListFacts()
	if err != nil {
		return result, err
	}
	result.Scanned = len(facts)
	type group struct {
		facts []MemoryFact
	}
	groups := map[string]*group{}
	for _, f := range facts {
		key := strings.ToLower(strings.TrimSpace(f.Title))
		if key == "" {
			key = strings.ToLower(f.ID)
		}
		if groups[key] == nil {
			groups[key] = &group{}
		}
		groups[key].facts = append(groups[key].facts, f)
	}

	for _, g := range groups {
		if len(g.facts) <= 1 {
			result.Kept += len(g.facts)
			continue
		}
		sort.Slice(g.facts, func(i, j int) bool {
			return g.facts[i].UpdatedAt > g.facts[j].UpdatedAt
		})
		result.Kept++
		for _, f := range g.facts[1:] {
			result.Removed++
			if dryRun {
				continue
			}
			path := filepath.Join(ms.workspace, f.Path)
			_ = os.Rename(path, path+".removed-"+f.UpdatedAt)
		}
	}

	if !dryRun {
		facts, err := ms.ListFacts()
		if err != nil {
			return result, err
		}
		if err := ms.WriteLongTerm(ms.BuildIndex(facts)); err != nil {
			return result, err
		}
	}
	return result, nil
}
