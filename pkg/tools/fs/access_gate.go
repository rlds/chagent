package fstools

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sync"
	"sync/atomic"

	"github.com/rlds/chagent/pkg/access"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

// 本文件实现 T31-082：把文件工具统一接入 pkg/access 的 VFS/os.Root 判定。
//
// 分层：
//   - accessGuard 由每个文件工具持有：保存 workspace/restrict/旧白名单与
//     可选的显式引擎；执行时懒读取进程级引擎（pkg/agent 初始化时注册）；
//   - callFS 是“单次工具调用作用域”的 fileSystem 适配器：enforce 模式下每次
//     路径访问都先经 access.FSGate 判定（复用 agent 层判定交接，避免重复消耗
//     一次性租约），再用 os.Root 实际打开（符号链接/TOCTOU 内核级防护）；
//     shadow/off/无引擎时完全回退既有实现（行为零变化）。
//
// 兼容性：fileSystem 接口保持不变，edit/patch 等既有逻辑无需改写；
// 只有工具入口改为用 accessGuard.newCallFS(ctx) 取适配器。

// modeLegacy 表示本次调用应完全沿用旧实现（未启用访问控制/shadow/off）。
type fsAccessMode int

const (
	// fsModeLegacy 沿用旧实现（无访问控制、off、或 shadow 无安全根回退）。
	fsModeLegacy fsAccessMode = iota
	// fsModeEnforce enforce：判定拒绝即失败关闭，必须使用 os.Root 根。
	fsModeEnforce
)

// accessGuard 是文件工具的访问控制接线。
type accessGuard struct {
	tool      string
	workspace string
	restrict  bool
	patterns  []*regexp.Regexp
	legacy    fileSystem
	engine    atomic.Pointer[access.Engine]
	// writeFamily 表示写类工具（edit/append/patch/write）：其内部读取按
	// Write 操作判定，保持“写授权隐含读”的旧语义。
	writeFamily bool
}

// newAccessGuard 构造文件工具访问接线：legacy 为既有实现（host/root/whitelist）。
func newAccessGuard(tool, workspace string, restrict bool, patterns []*regexp.Regexp) *accessGuard {
	return &accessGuard{
		tool:      tool,
		workspace: workspace,
		restrict:  restrict,
		patterns:  patterns,
		legacy:    buildFs(workspace, restrict, patterns),
	}
}

// asWriteFamily 标记为写类工具。
func (g *accessGuard) asWriteFamily() *accessGuard {
	if g != nil {
		g.writeFamily = true
	}
	return g
}

// SetEngine 显式注入访问控制引擎（测试/嵌入式用法；nil 表示恢复进程级读取）。
func (g *accessGuard) SetEngine(engine *access.Engine) {
	if g == nil {
		return
	}
	g.engine.Store(engine)
}

// engineOrProcess 返回生效引擎（显式注入优先，其次进程级注册）。
func (g *accessGuard) engineOrProcess() *access.Engine {
	if g == nil {
		return nil
	}
	if engine := g.engine.Load(); engine != nil {
		return engine
	}
	return access.ProcessEngine()
}

// mode 返回本次调用应使用的模式。
func (g *accessGuard) mode() fsAccessMode {
	engine := g.engineOrProcess()
	if engine == nil || engine.Mode() != access.ModeEnforce {
		return fsModeLegacy
	}
	return fsModeEnforce
}

// withCall 把本轮工具调用元数据写入 ctx（供判定与租约绑定使用）。
func (g *accessGuard) withCall(ctx context.Context, args map[string]any) context.Context {
	if g == nil {
		return ctx
	}
	call := access.ToolCall{
		Tool:       g.tool,
		Args:       args,
		Workspace:  g.workspace,
		AgentID:    toolshared.ToolAgentID(ctx),
		SessionKey: toolshared.ToolSessionKey(ctx),
		Channel:    toolshared.ToolChannel(ctx),
		ChatID:     toolshared.ToolChatID(ctx),
		ArgsDigest: access.ArgsDigest(args),
	}
	// 复用调用方预先写入的判定身份（测试/嵌入式按 agent 层同样的元数据调用）。
	if existing, ok := access.ToolCallFromContext(ctx); ok {
		if call.AgentID == "" {
			call.AgentID = existing.AgentID
		}
		if call.SessionKey == "" {
			call.SessionKey = existing.SessionKey
		}
		if call.TurnID == "" {
			call.TurnID = existing.TurnID
		}
		if call.Channel == "" {
			call.Channel = existing.Channel
		}
		if call.ChatID == "" {
			call.ChatID = existing.ChatID
		}
		if call.ToolCallID == "" {
			call.ToolCallID = existing.ToolCallID
		}
		if call.Workspace == "" {
			call.Workspace = existing.Workspace
		}
	}
	return access.WithToolCallContext(ctx, call)
}

// newCallFS 返回单次调用作用域的 fileSystem 适配器；调用方负责 Close。
func (g *accessGuard) newCallFS(ctx context.Context) *callFS {
	if g == nil {
		return &callFS{mode: fsModeLegacy, legacy: buildFs("", true, nil)}
	}
	return &callFS{
		ctx:    ctx,
		guard:  g,
		mode:   g.mode(),
		legacy: g.legacy,
		opens:  make(map[string]*callFSEntry),
	}
}

// callFSEntry 缓存单次调用内同一路径已判定/已打开的句柄，保证一个工具调用
// 对同一资源的多次操作只判定一次（不会消耗多次一次性租约）。
type callFSEntry struct {
	open   *access.FSOpen
	legacy bool
	err    error
}

// callFS 是绑定单次 ctx 的 fileSystem 实现。
type callFS struct {
	ctx    context.Context
	guard  *accessGuard
	mode   fsAccessMode
	legacy fileSystem

	mu    sync.Mutex
	opens map[string]*callFSEntry
}

// Close 关闭本次调用打开的 os.Root 句柄。
func (f *callFS) Close() error {
	if f == nil {
		return nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	var firstErr error
	for key, entry := range f.opens {
		if entry != nil && entry.open != nil {
			if err := entry.open.Close(); err != nil && firstErr == nil {
				firstErr = err
			}
		}
		delete(f.opens, key)
	}
	return firstErr
}

// acquire 返回路径对应的访问句柄；legacy=true 表示应回退旧实现。
func (f *callFS) acquire(path string, ops []access.Op) (*access.FSOpen, bool, error) {
	if f == nil || f.mode == fsModeLegacy {
		return nil, true, nil
	}
	key := path + "\x00" + opsKey(ops)
	f.mu.Lock()
	if entry, ok := f.opens[key]; ok {
		f.mu.Unlock()
		if entry.err != nil {
			return nil, false, entry.err
		}
		if entry.legacy {
			return nil, true, nil
		}
		return entry.open, false, nil
	}
	f.mu.Unlock()

	engine := f.guard.engineOrProcess()
	if engine == nil {
		// 引擎在调用期间被关闭：保守回退旧实现（交通灯由上层决定）。
		f.remember(key, &callFSEntry{legacy: true})
		return nil, true, nil
	}
	call, ok := access.ToolCallFromContext(f.ctx)
	if !ok {
		call = access.ToolCall{Tool: f.guard.tool, Workspace: f.guard.workspace}
	}
	gate := access.NewFSGate(engine)
	open, err := gate.Open(f.ctx, call, path, ops)
	if err != nil {
		if errors.Is(err, access.ErrNoSecureRoot) {
			// enforce 下无法映射到 os.Root 根（旧正则白名单无法等价迁移）：
			// 显式失败关闭并提示迁移，绝不回退到旧 host 访问。
			wrapped := fmt.Errorf(
				"拒绝访问：路径 %s 在 enforce 模式下缺少可用的 os.Root 授权根"+
					"（旧正则授权无法等价迁移，请改用 security.grants 绝对路径授权）", path)
			f.remember(key, &callFSEntry{err: wrapped})
			return nil, false, wrapped
		}
		wrapped := fmt.Errorf("%s", access.ToolDeniedMessage(access.Decision{Kind: access.DecisionDeny}, err))
		f.remember(key, &callFSEntry{err: wrapped})
		return nil, false, wrapped
	}
	f.remember(key, &callFSEntry{open: open})
	return open, false, nil
}

// remember 写入缓存（并发下以先写入者为准，句柄随 Close 释放）。
func (f *callFS) remember(key string, entry *callFSEntry) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.opens == nil {
		f.opens = make(map[string]*callFSEntry)
	}
	if existing, ok := f.opens[key]; ok {
		// 并发重复打开：关闭多余句柄，保留先写入者。
		if entry.open != nil && existing.open != entry.open {
			_ = entry.open.Close()
		}
		return
	}
	f.opens[key] = entry
}

// opsKey 生成操作集缓存键。
func opsKey(ops []access.Op) string {
	key := ""
	for _, op := range ops {
		key += string(op) + ","
	}
	return key
}

// --- fileSystem 实现（ctx 由 callFS 绑定） ---

// ReadFile 读取文件。
func (f *callFS) ReadFile(path string) ([]byte, error) {
	open, legacy, err := f.acquire(path, f.readOps())
	if err != nil {
		return nil, err
	}
	if legacy {
		return f.legacy.ReadFile(path)
	}
	return open.ReadFile()
}

// Open 打开文件。
func (f *callFS) Open(path string) (fs.File, error) {
	open, legacy, err := f.acquire(path, f.readOps())
	if err != nil {
		return nil, err
	}
	if legacy {
		return f.legacy.Open(path)
	}
	return open.Open()
}

// WriteFile 写入文件。
func (f *callFS) WriteFile(path string, data []byte) error {
	open, legacy, err := f.acquire(path, []access.Op{access.OpWrite})
	if err != nil {
		return err
	}
	if legacy {
		return f.legacy.WriteFile(path, data)
	}
	return open.WriteFile(data)
}

// RemoveFile 删除文件。
func (f *callFS) RemoveFile(path string) error {
	open, legacy, err := f.acquire(path, []access.Op{access.OpDelete})
	if err != nil {
		return err
	}
	if legacy {
		return f.legacy.RemoveFile(path)
	}
	return open.RemoveFile()
}

// ReadDir 列出目录。
func (f *callFS) ReadDir(path string) ([]os.DirEntry, error) {
	open, legacy, err := f.acquire(path, []access.Op{access.OpList})
	if err != nil {
		return nil, err
	}
	if legacy {
		return f.legacy.ReadDir(path)
	}
	return open.ReadDir()
}

// readOps 返回读类操作的判定操作集。
//
// 写类工具（edit/append/patch）在读取待修改文件时使用 Write 操作判定，
// 与旧“写授权隐含读”语义一致，也避免同一次edit触发两次判定。
func (f *callFS) readOps() []access.Op {
	if f.guard != nil && f.guard.writeFamily {
		return []access.Op{access.OpWrite}
	}
	return []access.Op{access.OpRead}
}

// statViaGuard 在 enforce 下用 os.Root 句柄 stat（不暴露 TOCTOU 窗口）。
func (f *callFS) statViaGuard(path string, ops []access.Op) (os.FileInfo, string, error) {
	open, legacy, err := f.acquire(path, ops)
	if err != nil {
		return nil, "", err
	}
	if legacy {
		resolved, resolveErr := validatePathWithAllowPaths(path, f.guard.workspace, f.guard.restrict, f.guard.patterns)
		if resolveErr != nil {
			return nil, "", fmt.Errorf("无效路径：%w", resolveErr)
		}
		info, statErr := os.Stat(resolved)
		return info, resolved, statErr
	}
	info, statErr := open.Stat()
	if statErr != nil {
		return nil, "", statErr
	}
	return info, open.RealPath(), nil
}

// --- 工具公共入口 ---

// resolveForMedia 为 send_file/load_image 提供经判定/根约束后的真实路径。
func (g *accessGuard) resolveForMedia(ctx context.Context, path string) (string, error) {
	fs := g.newCallFS(ctx)
	defer fs.Close()
	_, resolved, err := fs.statViaGuard(path, []access.Op{access.OpRead})
	if err != nil {
		return "", err
	}
	return filepath.Clean(resolved), nil
}

// legacyFS 返回 memory 写入护栏使用的旧实现（memory 目录在工作区内，
// 其读写语义由 memorywrite 包独立保护，这里保持行为不变）。
func (g *accessGuard) legacyFS() fileSystem {
	if g == nil {
		return nil
	}
	return g.legacy
}

// SetAccessEngine 为 read_file 注入访问控制引擎（测试/嵌入式用法）。
func (t *ReadFileTool) SetAccessEngine(engine *access.Engine) { t.access.SetEngine(engine) }

// SetAccessEngine 为 write_file 注入访问控制引擎。
func (t *WriteFileTool) SetAccessEngine(engine *access.Engine) { t.access.SetEngine(engine) }

// SetAccessEngine 为 edit_file 注入访问控制引擎。
func (t *EditFileTool) SetAccessEngine(engine *access.Engine) { t.access.SetEngine(engine) }

// SetAccessEngine 为 append_file 注入访问控制引擎。
func (t *AppendFileTool) SetAccessEngine(engine *access.Engine) { t.access.SetEngine(engine) }

// SetAccessEngine 为 send_file 注入访问控制引擎。
func (t *SendFileTool) SetAccessEngine(engine *access.Engine) { t.access.SetEngine(engine) }

// SetAccessEngine 为 load_image 注入访问控制引擎。
func (t *LoadImageTool) SetAccessEngine(engine *access.Engine) { t.access.SetEngine(engine) }
