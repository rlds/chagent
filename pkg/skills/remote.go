package skills

import (
	"context"
	"reflect"
	"strings"
	"time"

	"github.com/rlds/chagent/pkg/logger"
)

// RemoteSource 表示一个远端技能来源（当前仅 MCP Skills Beta，T31-032）。
//
// 约定：
//   - Source 返回展示用来源标识，例如 "mcp:chess-team"；
//   - Skills 必须是非阻塞的，只返回已经缓存的目录，网络拉取由实现自行异步完成；
//   - LoadSkill 负责远端请求、审计/审批、完整性校验，并返回可进入模型上下文的正文；
//     未命中/不可用/校验失败时返回 (\"\", false)，由调用方回退本地技能。
type RemoteSource interface {
	Source() string
	Skills() []SkillInfo
	LoadSkill(ctx context.Context, name string) (string, bool)
}

// remoteSkillLoadTimeout 是加载远端技能正文的最长耗时兜底。
// 远端实现自身还有更细的请求超时。
const remoteSkillLoadTimeout = 30 * time.Second

// SetRemoteSources 替换远端技能源。sources 为 nil 时清除（零行为变化）。
// localFirst 为真（默认）时本地技能优先；否则远端技能排在前面。
// 远端技能名必须以 "<server>:<skill>" 形式命名，因此默认不会遮蔽本地技能。
// 返回来源集合/优先级是否发生变化（用于上层只在实际变化时失效 prompt 缓存）。
func (sl *SkillsLoader) SetRemoteSources(sources []RemoteSource, localFirst bool) bool {
	if sl == nil {
		return false
	}
	filtered := make([]RemoteSource, 0, len(sources))
	for _, source := range sources {
		if source == nil {
			continue
		}
		filtered = append(filtered, source)
	}

	sl.remoteMu.Lock()
	defer sl.remoteMu.Unlock()
	changed := len(filtered) != len(sl.remoteSources) || (!localFirst) != sl.remoteFirst
	if !changed {
		for i := range filtered {
			if !sameRemoteSource(filtered[i], sl.remoteSources[i]) {
				changed = true
				break
			}
		}
	}
	sl.remoteSources = filtered
	sl.remoteFirst = !localFirst
	if changed {
		sl.remoteGeneration++
	}
	return changed
}

// RemoteSourceCount 返回当前挂载的远端技能源数量（用于可观测性与测试）。
func (sl *SkillsLoader) RemoteSourceCount() int {
	if sl == nil {
		return 0
	}
	sl.remoteMu.RLock()
	defer sl.remoteMu.RUnlock()
	return len(sl.remoteSources)
}

// SetRemoteCaller 设置远端技能加载审计使用的调用方标识。
// 空值表示不覆盖，交由远端来源使用自己的默认值。
func (sl *SkillsLoader) SetRemoteCaller(caller string) {
	if sl == nil {
		return
	}
	sl.remoteMu.Lock()
	defer sl.remoteMu.Unlock()
	sl.remoteCaller = caller
}

func (sl *SkillsLoader) remoteSnapshot() ([]RemoteSource, bool) {
	if sl == nil {
		return nil, false
	}
	sl.remoteMu.RLock()
	defer sl.remoteMu.RUnlock()
	return append([]RemoteSource(nil), sl.remoteSources...), sl.remoteFirst
}

func (sl *SkillsLoader) remoteCallerLabel() string {
	if sl == nil {
		return ""
	}
	sl.remoteMu.RLock()
	defer sl.remoteMu.RUnlock()
	return sl.remoteCaller
}

// RemoteRevision 返回远端技能目录的变更计数（来源集合变化 + 各来源目录变化），
// 供 ContextBuilder 判断 system prompt 缓存是否需要重建。
func (sl *SkillsLoader) RemoteRevision() uint64 {
	if sl == nil {
		return 0
	}
	sl.remoteMu.RLock()
	generation := sl.remoteGeneration
	sources := append([]RemoteSource(nil), sl.remoteSources...)
	sl.remoteMu.RUnlock()

	total := generation
	for _, source := range sources {
		if revisioned, ok := source.(interface{ CatalogRevision() uint64 }); ok {
			total += revisioned.CatalogRevision()
		}
	}
	return total
}

// sameRemoteSource 判断两个来源是否指向同一提供者。
// 指针类型按地址比较，避免对含互斥锁的结构体做深比较；非指针来源按标识比较。
func sameRemoteSource(a, b RemoteSource) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	av, bv := reflect.ValueOf(a), reflect.ValueOf(b)
	if av.Kind() != bv.Kind() {
		return false
	}
	if av.Kind() == reflect.Pointer {
		return av.Pointer() == bv.Pointer()
	}
	return a.Source() == b.Source()
}

// ListSkills 返回本地技能与远端技能合并后的目录。
// 没有任何远端技能源时与引入 MCP 远端技能前完全一致。
// 合并规则：按 localFirst 决定排序；完全同名条目保留先出现者（默认本地优先）。
func (sl *SkillsLoader) ListSkills() []SkillInfo {
	local := sl.listLocalSkills()
	sources, remoteFirst := sl.remoteSnapshot()
	if len(sources) == 0 {
		return local
	}

	remote := make([]SkillInfo, 0)
	for _, source := range sources {
		remote = append(remote, source.Skills()...)
	}
	if len(remote) == 0 {
		return local
	}

	var merged []SkillInfo
	if remoteFirst {
		merged = append(merged, remote...)
		merged = append(merged, local...)
	} else {
		merged = append(merged, local...)
		merged = append(merged, remote...)
	}

	// 同名冲突：保留先出现者（默认本地优先），不做静默替换。
	seen := make(map[string]struct{}, len(merged))
	out := make([]SkillInfo, 0, len(merged))
	for _, info := range merged {
		key := strings.ToLower(strings.TrimSpace(info.Name))
		if key == "" {
			continue
		}
		if _, exists := seen[key]; exists {
			logger.DebugCF("skills", "技能名称冲突，保留优先来源", map[string]any{
				"name":   info.Name,
				"source": info.Source,
			})
			continue
		}
		seen[key] = struct{}{}
		out = append(out, info)
	}
	return out
}

// LoadSkill 按名称加载技能正文。本地名（不含 ":"）优先走本地目录；
// 未命中时再向远端来源加载（远端名形如 "<server>:<skill>"）。
func (sl *SkillsLoader) LoadSkill(name string) (string, bool) {
	name = strings.TrimSpace(name)
	if name == "" {
		return "", false
	}

	sources, remoteFirst := sl.remoteSnapshot()
	loadLocal := func() (string, bool) {
		if !isLocalSkillName(name) {
			return "", false
		}
		return sl.loadLocalSkill(name)
	}
	loadRemote := func() (string, bool) {
		if len(sources) == 0 {
			return "", false
		}
		base := context.Background()
		if caller := sl.remoteCallerLabel(); caller != "" {
			base = WithRemoteCaller(base, caller)
		}
		ctx, cancel := context.WithTimeout(base, remoteSkillLoadTimeout)
		defer cancel()
		for _, source := range sources {
			if body, ok := source.LoadSkill(ctx, name); ok {
				return body, true
			}
		}
		return "", false
	}

	if remoteFirst {
		if body, ok := loadRemote(); ok {
			return body, true
		}
		return loadLocal()
	}
	if body, ok := loadLocal(); ok {
		return body, true
	}
	return loadRemote()
}

// isLocalSkillName 判断名称是否可能是本地技能名：本地技能名不允许包含
// ":"（ValidateSkillName 的约束），因此带 ":" 的名称只可能是远端技能。
func isLocalSkillName(name string) bool {
	return !strings.Contains(name, ":")
}
