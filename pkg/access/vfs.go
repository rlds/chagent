// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// 本文件实现 T31-082 的 VFS 门面：workspace + grant roots 的 os.Root 打开与
// 判定。设计要点（与 WS5 契约 §1/§3 一致）：
//
//   - 判定与打开使用同一份路径解析结果（ResolvePath 的 clean/real 双值），
//     实际打开一律经 os.Root（内核级约束），消除符号链接与 TOCTOU 绕过；
//   - 工作区快路径 → workspace os.Root；授权目录（config/legacy/lease）
//      → 对应授权根的 os.Root；两者都覆盖不到时返回 ErrNoSecureRoot，
//     由调用方（shadow）回退旧行为或（enforce）显式拒绝；
//   - 拒绝/审批失败统一返回带错误码的 error，由工具层转成模型可见文案。

// ErrNoSecureRoot 表示路径已被放行，但无法映射到可用的 os.Root 授权根。
//
// 典型场景：旧 allow_*_paths 是无法字面量化的正则（如裸 nickname），
// shadow 模式下调用方必须回退旧行为；enforce 模式下必须显式拒绝并提示迁移。
var ErrNoSecureRoot = errors.New("没有可用的 os.Root 授权根")

// ErrNoEngine 表示访问控制引擎未初始化（工具层应回退旧行为）。
var ErrNoEngine = errors.New("访问控制引擎未初始化")

// FSGate 是文件工具（T31-082）的判定 + os.Root 打开门面。
type FSGate struct {
	engine *Engine
}

// NewFSGate 创建文件访问门面；engine 为 nil 时所有 Open 返回 ErrNoEngine。
func NewFSGate(engine *Engine) *FSGate {
	return &FSGate{engine: engine}
}

// Check 对文件路径做一次判定并返回规范化后的 realpath。
//
// 优先复用 agent 层（Pipeline Gate）留下的判定结果（一次性），避免重复判定
// 消耗一次性租约；没有交接结果时在工具层独立判定。
func (g *FSGate) Check(ctx context.Context, call ToolCall, path string, ops []Op) (Decision, string, error) {
	decision, real, _, err := g.check(ctx, call, path, ops)
	return decision, real, err
}

// check 是判定实现：返回规范化 realpath 与判定结果；leasePath 非空表示判定由
// 租约授权（用于选择 os.Root 授权根）。
func (g *FSGate) check(ctx context.Context, call ToolCall, path string, ops []Op) (Decision, string, string, error) {
	if g == nil || g.engine == nil {
		return Decision{}, "", "", ErrNoEngine
	}
	clean, real, err := ResolvePath(call.Workspace, path)
	if err != nil {
		return Decision{}, "", "", err
	}
	_ = clean
	resource := Resource{Kind: KindFS, Path: real}
	if decision, lease, ok := g.engine.ConsumeHandoff(call, resource, ops); ok {
		if !decision.Allowed() {
			// 交接只记录允许结果；理论上不会出现，防御性失败关闭。
			return decision, real, "", fmt.Errorf("%w：交接结果不允许", ErrDenied)
		}
		leasePath := ""
		if lease != nil && lease.Resource.Kind == KindFS {
			leasePath = strings.TrimSpace(lease.Resource.Path)
		}
		return decision, real, leasePath, nil
	}
	req := requestFromCall(call, Resource{Kind: KindFS, Path: real}, ops)
	req.preNormalized = true
	_ = clean
	decision, lease, err := g.engine.Check(ctx, req)
	if err != nil {
		return decision, real, "", err
	}
	if !decision.Allowed() {
		return decision, real, "", fmt.Errorf("%w：%s", ErrDenied, decision.ToolVisibleReason())
	}
	leasePath := ""
	if lease != nil && lease.Resource.Kind == KindFS {
		leasePath = strings.TrimSpace(lease.Resource.Path)
	}
	return decision, real, leasePath, nil
}

// Open 完成判定并用 os.Root 打开目标（返回根 + 相对路径）。
//
// 返回的 *FSOpen 必须在操作完成后 Close（关闭 os.Root）。
func (g *FSGate) Open(ctx context.Context, call ToolCall, path string, ops []Op) (*FSOpen, error) {
	_, real, leasePath, err := g.check(ctx, call, path, ops)
	if err != nil {
		return nil, err
	}
	roots, err := g.rootCandidates(call, real, leasePath)
	if err != nil {
		return nil, err
	}
	if len(roots) == 0 {
		return nil, fmt.Errorf("%w：%s", ErrNoSecureRoot, real)
	}
	var lastErr error
	for _, rootPath := range roots {
		open, openErr := openRootFor(real, rootPath)
		if openErr == nil {
			return open, nil
		}
		lastErr = openErr
	}
	if lastErr == nil {
		lastErr = ErrNoSecureRoot
	}
	return nil, fmt.Errorf("%w：%s（%v）", ErrNoSecureRoot, real, lastErr)
}

// rootCandidates 返回可覆盖 real 的 os.Root 根候选（按具体程度从深到浅）。
func (g *FSGate) rootCandidates(call ToolCall, real string, leasePath string) ([]string, error) {
	if g == nil || g.engine == nil {
		return nil, ErrNoEngine
	}
	var roots []string
	// 1) 工作区根。
	if call.Workspace != "" {
		if _, workspaceReal, err := ResolvePath("", call.Workspace); err == nil && workspaceReal != "" {
			roots = append(roots, workspaceReal)
		}
	}
	// 2) 判定结果携带的租约资源路径（审批/租约授权的外部路径）。
	// 租约可能已在判定时被一次性消费，因此路径由判定结果一并带出。
	if strings.TrimSpace(leasePath) != "" {
		roots = append(roots, leasePath)
	}
	// 3) 策略允许的配置/legacy 授权根。
	if policy := g.engine.PolicySnapshot(); policy != nil {
		roots = append(roots, policy.RootCandidates(real)...)
	}
	return normalizeRootCandidates(roots, real), nil
}

// normalizeRootCandidates 去重、过滤不覆盖 real 的根，并按路径深度排序
// （越深的根越具体，优先使用，减少授权面）。
func normalizeRootCandidates(roots []string, real string) []string {
	seen := make(map[string]struct{}, len(roots))
	out := make([]string, 0, len(roots))
	for _, root := range roots {
		root = strings.TrimSpace(root)
		if root == "" {
			continue
		}
		if !filepath.IsAbs(root) {
			continue
		}
		if !IsWithin(real, root) {
			// 允许 real 等于文件本身：root 取父目录（由 openRootFor 处理）。
			if filepath.Clean(root) != filepath.Clean(real) {
				continue
			}
		}
		if _, ok := seen[root]; ok {
			continue
		}
		seen[root] = struct{}{}
		out = append(out, root)
	}
	sort.SliceStable(out, func(i, j int) bool {
		return len(out[i]) > len(out[j])
	})
	return out
}

// openRootFor 在指定授权根下打开 real：根可以是目录（real 位于其下），
// 也可以等于 real（文件授权 → 取父目录 + 文件名）。
func openRootFor(real, rootPath string) (*FSOpen, error) {
	rootPath = filepath.Clean(rootPath)
	real = filepath.Clean(real)

	rootDir := rootPath
	rel := ""
	if info, err := os.Stat(rootPath); err == nil {
		if !info.IsDir() {
			rootDir = filepath.Dir(rootPath)
			rel, err = filepath.Rel(rootDir, real)
			if err != nil {
				return nil, err
			}
		}
	} else if os.IsNotExist(err) {
		return nil, fmt.Errorf("授权根不存在：%s", rootPath)
	} else {
		return nil, err
	}
	if rel == "" {
		var err error
		rel, err = filepath.Rel(rootDir, real)
		if err != nil {
			return nil, err
		}
	}
	rel = filepath.Clean(rel)
	if rel == ".." || strings.HasPrefix(rel, ".."+string(filepath.Separator)) || filepath.IsAbs(rel) {
		return nil, fmt.Errorf("%w：%s 不在授权根 %s 内", ErrNoSecureRoot, real, rootDir)
	}
	root, err := os.OpenRoot(rootDir)
	if err != nil {
		return nil, err
	}
	// Windows 上 os.Root API 只接受正斜杠。
	return &FSOpen{root: root, rel: filepath.ToSlash(rel), realPath: real, rootPath: rootDir}, nil
}

// FSOpen 是一次已判定且用 os.Root 打开的访问句柄。
type FSOpen struct {
	root     *os.Root
	rel      string
	realPath string
	rootPath string
}

// RealPath 返回规范化后的绝对路径（可用于审计/展示，不用于绕过 os.Root 打开）。
func (o *FSOpen) RealPath() string {
	if o == nil {
		return ""
	}
	return o.realPath
}

// RootPath 返回 os.Root 的根路径。
func (o *FSOpen) RootPath() string {
	if o == nil {
		return ""
	}
	return o.rootPath
}

// Close 关闭底层 os.Root。
func (o *FSOpen) Close() error {
	if o == nil || o.root == nil {
		return nil
	}
	err := o.root.Close()
	o.root = nil
	return err
}

func (o *FSOpen) fsPathErr(op string, err error) error {
	if err == nil {
		return nil
	}
	if os.IsNotExist(err) {
		return fmt.Errorf("%s失败：文件不存在：%w", op, err)
	}
	if os.IsPermission(err) || isEscapeErr(err) {
		return fmt.Errorf("%s失败：拒绝访问：%w", op, err)
	}
	return fmt.Errorf("%s失败：%w", op, err)
}

// isEscapeErr 识别 os.Root 越界错误（不同 Go 版本文案不同）。
func isEscapeErr(err error) bool {
	if err == nil {
		return false
	}
	msg := err.Error()
	return strings.Contains(msg, "escapes from parent") ||
		strings.Contains(msg, "outside of parent") ||
		strings.Contains(msg, "path escapes") ||
		strings.Contains(msg, "permission denied")
}

// ReadFile 读取已打开目标的内容。
func (o *FSOpen) ReadFile() ([]byte, error) {
	data, err := o.root.ReadFile(o.rel)
	if err != nil {
		return nil, o.fsPathErr("读取文件", err)
	}
	return data, nil
}

// Open 打开目标文件（调用方负责 Close）。
func (o *FSOpen) Open() (fs.File, error) {
	f, err := o.root.Open(o.rel)
	if err != nil {
		return nil, o.fsPathErr("打开文件", err)
	}
	return f, nil
}

// Stat 返回目标信息。
func (o *FSOpen) Stat() (fs.FileInfo, error) {
	info, err := o.root.Stat(o.rel)
	if err != nil {
		return nil, o.fsPathErr("访问文件", err)
	}
	return info, nil
}

// ReadDir 列出目标目录。
func (o *FSOpen) ReadDir() ([]os.DirEntry, error) {
	entries, err := fs.ReadDir(o.root.FS(), o.rel)
	if err != nil {
		return nil, o.fsPathErr("读取目录", err)
	}
	return entries, nil
}

// WriteFile 以“同目录临时文件 + 原子重命名”的方式写入目标（os.Root 内）。
func (o *FSOpen) WriteFile(data []byte) error {
	dir := filepath.Dir(o.rel)
	if dir != "." && dir != "/" {
		if err := o.root.MkdirAll(dir, 0o755); err != nil {
			return fmt.Errorf("创建父目录失败：%w", err)
		}
	}
	tmpRel := fmt.Sprintf("%s/.chagent-tmp-%d-%d", dir, os.Getpid(), time.Now().UnixNano())
	if dir == "." || dir == "/" {
		tmpRel = fmt.Sprintf(".chagent-tmp-%d-%d", os.Getpid(), time.Now().UnixNano())
	}
	tmpFile, err := o.root.OpenFile(tmpRel, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		_ = o.root.Remove(tmpRel)
		return fmt.Errorf("打开临时文件失败：%w", err)
	}
	if _, err := tmpFile.Write(data); err != nil {
		_ = tmpFile.Close()
		_ = o.root.Remove(tmpRel)
		return fmt.Errorf("写入临时文件失败：%w", err)
	}
	// 关键：重命名前必须强制同步到存储介质，保证闪存存储可靠性。
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		_ = o.root.Remove(tmpRel)
		return fmt.Errorf("同步临时文件失败：%w", err)
	}
	if err := tmpFile.Close(); err != nil {
		_ = o.root.Remove(tmpRel)
		return fmt.Errorf("关闭临时文件失败：%w", err)
	}
	if err := o.root.Rename(tmpRel, o.rel); err != nil {
		_ = o.root.Remove(tmpRel)
		return fmt.Errorf("重命名临时文件覆盖目标失败：%w", err)
	}
	if dirFile, err := o.root.Open("."); err == nil {
		_ = dirFile.Sync()
		_ = dirFile.Close()
	}
	return nil
}

// RemoveFile 删除目标文件。
func (o *FSOpen) RemoveFile() error {
	if err := o.root.Remove(o.rel); err != nil {
		return o.fsPathErr("删除文件", err)
	}
	return nil
}

// requestFromCall 把工具调用元数据转换为访问判定请求。
func requestFromCall(call ToolCall, resource Resource, ops []Op) Request {
	args := call.Args
	digest := call.ArgsDigest
	if digest == "" && len(args) > 0 {
		digest = ArgsDigest(args)
	}
	return Request{
		AgentID:    call.AgentID,
		Workspace:  call.Workspace,
		SessionKey: call.SessionKey,
		TurnID:     call.TurnID,
		Channel:    call.Channel,
		ChatID:     call.ChatID,
		Tool:       call.Tool,
		ToolCallID: call.ToolCallID,
		Resource:   resource,
		Ops:        append([]Op(nil), ops...),
		ArgsDigest: digest,
		Args:       args,
		Risk:       RiskForOps(ops),
	}
}

// ToolDeniedMessage 生成工具层拒绝文案（统一错误码与可解释说明）。
func ToolDeniedMessage(decision Decision, err error) string {
	return FormatDeniedToolContent(decision, err)
}

// CheckProcTool 是工具层进程/程序判定的入口（T31-083）。
//
// program 为调用方已解析的程序（绝对路径或 PATH 名）；内部再次 NormalizeProgram
// 以保证与 agent 层判定交接的规范化结果一致。优先消费 agent 层判定交接，
// 避免重复消耗一次性租约。
func (e *Engine) CheckProcTool(ctx context.Context, call ToolCall, program string) (Decision, *Lease, error) {
	if e == nil {
		return Decision{Kind: DecisionAllow, Mode: ModeOff, Reason: "访问控制未初始化"}, nil, nil
	}
	normalized := NormalizeProgram(program)
	resource := Resource{Kind: KindProc, Program: normalized}
	if decision, lease, ok := e.ConsumeHandoff(call, resource, []Op{OpExec}); ok {
		if !decision.Allowed() {
			return decision, lease, fmt.Errorf("%w：交接结果不允许", ErrDenied)
		}
		return decision, lease, nil
	}
	req := requestFromCall(call, resource, []Op{OpExec})
	req.Risk = RiskHigh
	decision, lease, err := e.Check(ctx, req)
	if err != nil {
		return decision, lease, err
	}
	if !decision.Allowed() {
		return decision, nil, fmt.Errorf("%w：%s", ErrDenied, decision.ToolVisibleReason())
	}
	return decision, lease, nil
}
