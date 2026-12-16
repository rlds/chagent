package skills

import (
	"context"
	"fmt"
	"sync"
	"time"

	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/rlds/chagent/pkg/config"
	"github.com/rlds/chagent/pkg/logger"
	chmcp "github.com/rlds/chagent/pkg/mcp"
)

// Endpoint 提供某个 MCP server 的当前连接。每次调用都应解析到 manager 中的
// 最新 session，因此 manager 重连后客户端无需重建。
type Endpoint interface {
	// ServerName 是配置中的 MCP server 名称（也是技能命名前缀）。
	ServerName() string
	// Connection 返回当前 SDK client 与 session。
	Connection() (*sdkmcp.Client, *sdkmcp.ClientSession, error)
}

// managerEndpoint 把 pkg/mcp.Manager 的某个 server 连接适配为 Endpoint。
type managerEndpoint struct {
	manager    *chmcp.Manager
	serverName string
}

// NewManagerEndpoint 返回基于 manager 当前连接的 Endpoint（惰性解析）。
func NewManagerEndpoint(manager *chmcp.Manager, serverName string) Endpoint {
	return &managerEndpoint{manager: manager, serverName: serverName}
}

// ServerName 实现 Endpoint。
func (e *managerEndpoint) ServerName() string { return e.serverName }

// Connection 实现 Endpoint。
func (e *managerEndpoint) Connection() (*sdkmcp.Client, *sdkmcp.ClientSession, error) {
	if e.manager == nil {
		return nil, nil, fmt.Errorf("MCP manager 为空")
	}
	conn, ok := e.manager.GetServer(e.serverName)
	if !ok || conn == nil || conn.Session == nil || conn.Client == nil {
		return nil, nil, fmt.Errorf("MCP server %s 未连接", e.serverName)
	}
	return conn.Client, conn.Session, nil
}

// initialRefreshTimeout 限制建立连接时的首次目录同步耗时，避免技能服务端
// 异常拖慢 Agent 启动；失败后由 Skills() 的后台刷新重试。
const initialRefreshTimeout = 5 * time.Second

// NewClients 为 manager 中所有声明 Skills 扩展且为 Modern 的 server 创建客户端。
//
// 返回的 map 以 MCP server 名为键；未声明扩展/旧协议/未连接的 server 不出现在
// 结果中（开关关闭时调用方不应调用本函数）。创建后对每个 server 同步做一次
// 首次目录拉取（限时 5 秒，失败仅告警并保留空目录，后续按 TTL 异步重试）。
func NewClients(manager *chmcp.Manager, cfg config.MCPClientSkillsConfig) map[string]*Client {
	if manager == nil || !cfg.Enabled {
		// 开关关闭（默认）：不创建客户端、不发起任何 skills/* 请求。
		return nil
	}
	opts := Options{
		CacheTTL:        configCacheTTL(cfg.EffectiveCacheTTL()),
		RequestTimeout:  time.Duration(cfg.EffectiveRequestTimeout()) * time.Second,
		RequireApproval: cfg.RequireApproval,
		Caller:          "chagent",
	}
	if cfg.RequireApproval {
		// T31-033：require_approval=true 时注入 WS5 审批器，技能加载前经
		// access.Broker 审批并校验租约；引擎未初始化/审批不可用即失败关闭。
		opts.Approver = NewAccessApprover()
	}

	var (
		mu      sync.Mutex
		wg      sync.WaitGroup
		clients = make(map[string]*Client, len(manager.GetServers()))
	)
	for serverName := range manager.GetServers() {
		serverName := serverName
		wg.Add(1)
		go func() {
			defer wg.Done()
			client, ok := NewClient(NewManagerEndpoint(manager, serverName), opts)
			if !ok {
				return
			}

			ctx, cancel := context.WithTimeout(context.Background(), initialRefreshTimeout)
			defer cancel()
			if err := client.Refresh(ctx); err != nil {
				logger.WarnCF("mcp_skills", "首次拉取 MCP 技能目录失败，稍后重试；本地 Skills 不受影响",
					map[string]any{"server": serverName, "error": err.Error()})
			}

			mu.Lock()
			clients[serverName] = client
			mu.Unlock()
		}()
	}
	wg.Wait()

	if len(clients) == 0 {
		return nil
	}
	names := make([]string, 0, len(clients))
	for name := range clients {
		names = append(names, name)
	}
	logger.InfoCF("mcp_skills", "已启用 MCP Skills Beta 客户端", map[string]any{
		"servers": names,
	})
	return clients
}

// configCacheTTL 把配置的秒数转换为 Options.CacheTTL 语义：
// 0=采用服务端 ttl、>0 固定秒数、<0 禁用缓存。
func configCacheTTL(seconds int) time.Duration {
	return time.Duration(seconds) * time.Second
}
