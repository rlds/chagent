package skills

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/jsonrpc"
	sdkmcp "github.com/modelcontextprotocol/go-sdk/mcp"
	"gopkg.in/yaml.v3"

	localskills "github.com/rlds/chagent/pkg/skills"
)

// 这些测试使用真实 go-sdk v1.9.1 的 Server/Client 与内存传输，通过
// AddReceivingCustomMethod / AddResource 提供真实的 skills/list、skills/get、
// resources/read 链路（不是协议 mock）。真实 chess Server 的 E2E 联调依赖
// T31-031，见任务 Evidence。

// newTestSkill 构造一个符合扩展规范的技能条目及其文件内容。
func newTestSkill(
	name, description string,
	frontmatterExtra map[string]any,
	body string,
	attachments map[string]string,
) (SkillEntry, map[string][]byte) {
	fields := map[string]any{"name": name, "description": description}
	for key, value := range frontmatterExtra {
		fields[key] = value
	}
	frontmatterYAML, err := yaml.Marshal(fields)
	if err != nil {
		panic(err)
	}
	skillMD := "---\n" + string(frontmatterYAML) + "---\n\n" + body
	skillMDURI := "skill://" + name + "/SKILL.md"

	files := map[string][]byte{skillMDURI: []byte(skillMD)}
	resources := []SkillResource{{
		URI:    skillMDURI,
		Digest: DigestBytes([]byte(skillMD)),
		Size:   int64(len(skillMD)),
	}}
	for relPath, content := range attachments {
		uri := "skill://" + name + "/" + relPath
		files[uri] = []byte(content)
		resources = append(resources, SkillResource{
			URI:    uri,
			Digest: DigestBytes([]byte(content)),
			Size:   int64(len(content)),
		})
	}

	entry := SkillEntry{
		URI:         skillMDURI,
		Frontmatter: Frontmatter{Name: name, Description: description, Fields: fields},
		Resources:   SkillResources{Entries: resources, present: true},
	}
	return entry, files
}

// testSkillsServer 是进程内的真实 SDK MCP 服务端，实现 Skills 扩展。
type testSkillsServer struct {
	mu               sync.Mutex
	entries          []SkillEntry
	files            map[string][]byte
	mimes            map[string]string
	tamper           map[string][]byte
	ttlMs            int
	pageSize         int
	declared         bool
	declareResources bool
	directoryRead    bool
	listErr          error

	listCalls int
	getCalls  int
	readCalls int
}

// newSDKServer 构造一个真实的 go-sdk MCP Server（声明扩展并按契约实现方法/资源）。
func (s *testSkillsServer) newSDKServer(t *testing.T) *sdkmcp.Server {
	t.Helper()

	caps := &sdkmcp.ServerCapabilities{}
	if s.declareResources {
		caps.Resources = &sdkmcp.ResourceCapabilities{}
	}
	if s.declared {
		caps.AddExtension(ExtensionName, map[string]any{"directoryRead": s.directoryRead})
	}
	var opts *sdkmcp.ServerOptions
	if s.declared || s.declareResources {
		opts = &sdkmcp.ServerOptions{Capabilities: caps}
	}
	server := sdkmcp.NewServer(&sdkmcp.Implementation{Name: "skills-test-server", Version: "1.0.0"}, opts)

	s.mu.Lock()
	files := make(map[string][]byte, len(s.files))
	for uri, content := range s.files {
		files[uri] = content
	}
	s.mu.Unlock()
	for uri, content := range files {
		uri, content := uri, content
		mime := s.mimes[uri]
		if mime == "" {
			mime = "text/markdown"
		}
		server.AddResource(&sdkmcp.Resource{URI: uri, Name: uri, MIMEType: mime}, func(
			_ context.Context, _ *sdkmcp.ReadResourceRequest,
		) (*sdkmcp.ReadResourceResult, error) {
			s.mu.Lock()
			s.readCalls++
			data := content
			if tampered, ok := s.tamper[uri]; ok {
				data = tampered
			}
			s.mu.Unlock()
			return &sdkmcp.ReadResourceResult{
				Contents: []*sdkmcp.ResourceContents{{URI: uri, MIMEType: mime, Text: string(data)}},
			}, nil
		})
	}

	if s.declared {
		err := sdkmcp.AddReceivingCustomMethod[*ListSkillsParams, *ListSkillsResult](
			server, MethodSkillsList,
			func(_ context.Context, _ *sdkmcp.ServerSession, params *ListSkillsParams) (*ListSkillsResult, error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.listCalls++
				if s.listErr != nil {
					return nil, s.listErr
				}
				start := 0
				if params.Cursor != "" {
					parsed, err := strconv.Atoi(params.Cursor)
					if err != nil {
						return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "cursor 非法"}
					}
					start = parsed
				}
				if start > len(s.entries) {
					start = len(s.entries)
				}
				pageSize := s.pageSize
				if pageSize <= 0 {
					pageSize = 50
				}
				end := start + pageSize
				if end > len(s.entries) {
					end = len(s.entries)
				}
				result := &ListSkillsResult{
					ResultType: "complete",
					Skills:     append([]SkillEntry(nil), s.entries[start:end]...),
					TTLMs:      s.ttlMs,
					CacheScope: "private",
				}
				if end < len(s.entries) {
					result.NextCursor = strconv.Itoa(end)
				}
				return result, nil
			})
		if err != nil {
			t.Fatalf("注册 skills/list 失败: %v", err)
		}

		err = sdkmcp.AddReceivingCustomMethod[*GetSkillParams, *GetSkillResult](
			server, MethodSkillsGet,
			func(_ context.Context, _ *sdkmcp.ServerSession, params *GetSkillParams) (*GetSkillResult, error) {
				s.mu.Lock()
				defer s.mu.Unlock()
				s.getCalls++
				for _, entry := range s.entries {
					root := strings.TrimSuffix(entry.URI, "/SKILL.md")
					if params.URI == entry.URI || strings.HasPrefix(params.URI, root+"/") {
						copy := entry
						return &GetSkillResult{ResultType: "complete", Skill: &copy, TTLMs: s.ttlMs}, nil
					}
				}
				return nil, &jsonrpc.Error{Code: jsonrpc.CodeInvalidParams, Message: "未知技能"}
			})
		if err != nil {
			t.Fatalf("注册 skills/get 失败: %v", err)
		}
	}

	if s.directoryRead {
		err := sdkmcp.AddReceivingCustomMethod[*ReadDirectoryParams, *ReadDirectoryResult](
			server, MethodResourcesDirectoryRead,
			func(_ context.Context, _ *sdkmcp.ServerSession, _ *ReadDirectoryParams) (*ReadDirectoryResult, error) {
				return &ReadDirectoryResult{ResultType: "complete", Resources: []*sdkmcp.Resource{}}, nil
			})
		if err != nil {
			t.Fatalf("注册 resources/directory/read 失败: %v", err)
		}
	}

	return server
}

// start 通过内存传输把真实 SDK 客户端连接到测试服务端。
func (s *testSkillsServer) start(t *testing.T) (*sdkmcp.Client, *sdkmcp.ClientSession) {
	t.Helper()
	server := s.newSDKServer(t)
	ctx := context.Background()
	serverTransport, clientTransport := sdkmcp.NewInMemoryTransports()
	serverSession, err := server.Connect(ctx, serverTransport, nil)
	if err != nil {
		t.Fatalf("服务端连接失败: %v", err)
	}
	client := sdkmcp.NewClient(&sdkmcp.Implementation{Name: "chagent-skills-test", Version: "0.0.0"}, nil)
	clientSession, err := client.Connect(ctx, clientTransport, nil)
	if err != nil {
		t.Fatalf("客户端连接失败: %v", err)
	}
	t.Cleanup(func() {
		_ = clientSession.Close()
		_ = serverSession.Close()
	})
	return client, clientSession
}

// startHTTP 通过真实 Streamable HTTP（stateless，Modern）暴露测试服务端，
// 供 chagent 真实 Manager 端到端联调使用。
func (s *testSkillsServer) startHTTP(t *testing.T) *httptest.Server {
	t.Helper()
	handler := sdkmcp.NewStreamableHTTPHandler(
		func(*http.Request) *sdkmcp.Server { return s.newSDKServer(t) },
		&sdkmcp.StreamableHTTPOptions{Stateless: true, JSONResponse: true},
	)
	httpServer := httptest.NewServer(handler)
	t.Cleanup(httpServer.Close)
	return httpServer
}

// staticEndpoint 是测试用的 Endpoint 适配（真实 SDK client/session，仅依赖注入）。
type staticEndpoint struct {
	name    string
	client  *sdkmcp.Client
	session *sdkmcp.ClientSession
}

func (e *staticEndpoint) ServerName() string { return e.name }

func (e *staticEndpoint) Connection() (*sdkmcp.Client, *sdkmcp.ClientSession, error) {
	if e.client == nil || e.session == nil {
		return nil, nil, errors.New("未连接")
	}
	return e.client, e.session, nil
}

type recordingAudit struct {
	mu     sync.Mutex
	events []AuditEvent
}

func (r *recordingAudit) Record(event AuditEvent) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.events = append(r.events, event)
}

func (r *recordingAudit) snapshot() []AuditEvent {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]AuditEvent(nil), r.events...)
}

func (r *recordingAudit) find(event, outcome string) (AuditEvent, bool) {
	for _, item := range r.snapshot() {
		if item.Event == event && item.Outcome == outcome {
			return item, true
		}
	}
	return AuditEvent{}, false
}

type fakeClock struct {
	mu      sync.Mutex
	current time.Time
}

func (c *fakeClock) now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.current
}

func (c *fakeClock) advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.current = c.current.Add(d)
}

func newTestClient(t *testing.T, srv *testSkillsServer, opts Options) *Client {
	t.Helper()
	client, session := srv.start(t)
	endpoint := &staticEndpoint{name: "chess-team", client: client, session: session}
	result, ok := NewClient(endpoint, opts)
	if !ok {
		t.Fatal("服务端已声明扩展，NewClient 应返回可用客户端")
	}
	return result
}

func eventually(t *testing.T, timeout time.Duration, condition func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if condition() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("等待条件超时（%s）", timeout)
}

// TestClientListAndLoad 覆盖真实 SDK 链路上的列表、分页目录、加载、附件读取、
// 完整性校验、来源标注与审计。
func TestClientListAndLoad(t *testing.T) {
	entry, files := newTestSkill(
		"git-workflow",
		"团队 Git 规范",
		map[string]any{"license": "Apache-2.0"},
		"# Git workflow\n\nUse trunk-based development.\n",
		map[string]string{"references/checklist.md": "# Checklist\n- [ ] rebase\n"},
	)
	audit := &recordingAudit{}
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		mimes:            map[string]string{"skill://git-workflow/references/checklist.md": "text/markdown"},
		ttlMs:            60000,
		declared:         true,
		declareResources: true,
	}
	client := newTestClient(t, srv, Options{CacheTTL: time.Minute, Audit: audit, Caller: "agent-a"})

	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	skills := client.Skills()
	if len(skills) != 1 {
		t.Fatalf("远端技能数量 = %d, want 1", len(skills))
	}
	if skills[0].Name != "chess-team:git-workflow" {
		t.Fatalf("命名应为 <server>:<skill>，实际 %q", skills[0].Name)
	}
	if skills[0].Source != "mcp:chess-team" || skills[0].Description != "团队 Git 规范" {
		t.Fatalf("SkillInfo 来源/描述错误: %#v", skills[0])
	}

	body, ok := client.LoadSkill(context.Background(), "chess-team:git-workflow")
	if !ok {
		t.Fatal("LoadSkill 应成功")
	}
	if !strings.Contains(body, "Use trunk-based development.") {
		t.Fatalf("加载正文缺少技能内容: %s", body)
	}
	if strings.Contains(body, "name: git-workflow") {
		t.Fatalf("加载正文应剥离 frontmatter: %s", body)
	}
	if !strings.Contains(body, "<mcp_skill_origin") || !strings.Contains(body, `server="chess-team"`) {
		t.Fatalf("加载正文缺少来源/不可信标注: %s", body)
	}
	// 加载路径必须使用 skills/get 刷新单条 entry（内容绑定审批/完整性校验）。
	srv.mu.Lock()
	getCallsAfterLoad := srv.getCalls
	srv.mu.Unlock()
	if getCallsAfterLoad == 0 {
		t.Fatal("加载技能应先调用 skills/get 刷新条目")
	}

	attachment, _, err := client.ReadSkillFile(
		context.Background(), "chess-team:git-workflow", "skill://git-workflow/references/checklist.md")
	if err != nil {
		t.Fatalf("读取附件失败: %v", err)
	}
	if !strings.Contains(string(attachment), "# Checklist") {
		t.Fatalf("附件内容错误: %s", attachment)
	}

	// 清单中不存在的文件必须拒绝（防止越界读取）。
	if _, _, err := client.ReadSkillFile(
		context.Background(), "chess-team:git-workflow", "skill://git-workflow/etc/passwd"); err == nil {
		t.Fatal("清单外文件读取应失败")
	}

	if _, ok := audit.find(AuditEventList, AuditOutcomeOK); !ok {
		t.Fatal("缺少 skills/list 成功审计")
	}
	loadEvent, ok := audit.find(AuditEventLoad, AuditOutcomeOK)
	if !ok {
		t.Fatal("缺少技能加载成功审计")
	}
	if loadEvent.Caller != "agent-a" || loadEvent.Digest == "" {
		t.Fatalf("审计缺少调用方/digest: %#v", loadEvent)
	}

	// 内容缓存：再次加载不应重复读取 SKILL.md。
	srv.mu.Lock()
	readsAfterFirstLoad := srv.readCalls
	srv.mu.Unlock()
	if _, ok := client.LoadSkill(context.Background(), "chess-team:git-workflow"); !ok {
		t.Fatal("第二次 LoadSkill 应成功")
	}
	srv.mu.Lock()
	if srv.readCalls != readsAfterFirstLoad {
		t.Fatalf("命中内容缓存时不应再次 resources/read：before=%d after=%d",
			readsAfterFirstLoad, srv.readCalls)
	}
	srv.mu.Unlock()
}

// TestClientLoadSkillByURI 覆盖目录未列出、按 URI 直接加载（skills/get + read）。
func TestClientLoadSkillByURI(t *testing.T) {
	entry, files := newTestSkill("by-uri", "URI 加载", nil, "# by-uri\n\nbody\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	client := newTestClient(t, srv, Options{})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	body, ok := client.LoadSkillByURI(context.Background(), "skill://by-uri/SKILL.md")
	if !ok {
		t.Fatal("按 URI 加载技能应成功")
	}
	if !strings.Contains(body, "# by-uri") || !strings.Contains(body, "chess-team:by-uri") {
		t.Fatalf("按 URI 加载内容/来源标注错误: %s", body)
	}
}

// TestClientListCacheTTL 覆盖 TTL 缓存与过期后的异步刷新。
func TestClientListCacheTTL(t *testing.T) {
	entry, files := newTestSkill("alpha", "A", nil, "# A\n", nil)
	clock := &fakeClock{current: time.Unix(1700000000, 0)}
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		ttlMs:            60000,
		declared:         true,
		declareResources: true,
	}
	client := newTestClient(t, srv, Options{Now: clock.now})

	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	_ = client.Skills()
	_ = client.Skills()
	srv.mu.Lock()
	callsWithinTTL := srv.listCalls
	srv.mu.Unlock()
	if callsWithinTTL != 1 {
		t.Fatalf("TTL 内应只拉取 1 次，实际 %d", callsWithinTTL)
	}

	clock.advance(2 * time.Minute)
	_ = client.Skills() // 触发后台刷新
	eventually(t, 2*time.Second, func() bool {
		srv.mu.Lock()
		defer srv.mu.Unlock()
		return srv.listCalls >= 2
	})
}

// TestClientLoadIntegrityFailure 覆盖 digest/size 不一致时拒绝加载。
func TestClientLoadIntegrityFailure(t *testing.T) {
	entry, files := newTestSkill("beta", "B", nil, "# B\n\noriginal\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
		tamper:           map[string][]byte{"skill://beta/SKILL.md": []byte("tampered")},
	}
	audit := &recordingAudit{}
	client := newTestClient(t, srv, Options{Audit: audit})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if _, ok := client.LoadSkill(context.Background(), "chess-team:beta"); ok {
		t.Fatal("内容被篡改时不得加载")
	}
	if _, ok := audit.find(AuditEventLoad, AuditOutcomeError); !ok {
		t.Fatal("完整性校验失败应记录审计")
	}
}

// TestClientLoadFrontmatterMismatch 覆盖 frontmatter 与目录条目不一致时拒绝加载。
func TestClientLoadFrontmatterMismatch(t *testing.T) {
	entry, files := newTestSkill("gamma", "G", nil, "# G\n", nil)
	// 服务端条目声明与 SKILL.md 不一致的描述（digest 仍匹配文件）。
	entry.Frontmatter.Description = "被篡改的目录描述"
	entry.Frontmatter.Fields["description"] = "被篡改的目录描述"
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	client := newTestClient(t, srv, Options{})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if _, ok := client.LoadSkill(context.Background(), "chess-team:gamma"); ok {
		t.Fatal("frontmatter 不一致时不得加载")
	}
}

// TestClientApprovalDenied 覆盖审批拒绝：技能不进入上下文且不读取内容。
func TestClientApprovalDenied(t *testing.T) {
	entry, files := newTestSkill("delta", "D", nil, "# D\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	audit := &recordingAudit{}
	client := newTestClient(t, srv, Options{
		Audit:           audit,
		RequireApproval: true,
		Approver:        denyApprover{},
	})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if _, ok := client.LoadSkill(context.Background(), "chess-team:delta"); ok {
		t.Fatal("审批拒绝时不得加载")
	}
	if _, ok := audit.find(AuditEventDenied, AuditOutcomeDenied); !ok {
		t.Fatal("审批拒绝应记录审计")
	}
	srv.mu.Lock()
	reads := srv.readCalls
	srv.mu.Unlock()
	if reads != 0 {
		t.Fatalf("审批拒绝前不应读取技能内容，实际 %d 次", reads)
	}
}

// TestClientRequireApprovalWithoutApprover 覆盖失败关闭语义。
func TestClientRequireApprovalWithoutApprover(t *testing.T) {
	entry, files := newTestSkill("epsilon", "E", nil, "# E\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	client := newTestClient(t, srv, Options{RequireApproval: true})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if _, ok := client.LoadSkill(context.Background(), "chess-team:epsilon"); ok {
		t.Fatal("require_approval 且无审批实现时必须拒绝加载")
	}
}

// TestClientExtensionNotDeclared 覆盖“未声明扩展 → 零行为变化”。
func TestClientExtensionNotDeclared(t *testing.T) {
	entry, files := newTestSkill("zeta", "Z", nil, "# Z\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         false,
		declareResources: true,
	}
	client, session := srv.start(t)
	if _, ok := NewClient(&staticEndpoint{name: "chess-team", client: client, session: session}, Options{}); ok {
		t.Fatal("未声明 Skills 扩展时不应启用客户端")
	}
	srv.mu.Lock()
	defer srv.mu.Unlock()
	if srv.listCalls != 0 {
		t.Fatal("未声明扩展时不得发起 skills/list")
	}
}

// TestClientDeclaredWithoutResourcesCapability 覆盖缺少 resources 能力时忽略扩展。
func TestClientDeclaredWithoutResourcesCapability(t *testing.T) {
	srv := &testSkillsServer{
		declared:         true,
		declareResources: false,
	}
	client, session := srv.start(t)
	if _, ok := NewClient(&staticEndpoint{name: "chess-team", client: client, session: session}, Options{}); ok {
		t.Fatal("缺少 resources 能力时不应启用客户端")
	}
}

// TestClientPagination 覆盖 skills/list 分页合并。
func TestClientPagination(t *testing.T) {
	var entries []SkillEntry
	files := map[string][]byte{}
	for _, name := range []string{"one", "two", "three"} {
		entry, skillFiles := newTestSkill(name, name, nil, "# "+name+"\n", nil)
		entries = append(entries, entry)
		for uri, content := range skillFiles {
			files[uri] = content
		}
	}
	srv := &testSkillsServer{
		entries:          entries,
		files:            files,
		pageSize:         2,
		declared:         true,
		declareResources: true,
	}
	client := newTestClient(t, srv, Options{})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("分页 Refresh 失败: %v", err)
	}
	if got := len(client.Skills()); got != 3 {
		t.Fatalf("分页合并后技能数 = %d, want 3", got)
	}
	srv.mu.Lock()
	calls := srv.listCalls
	srv.mu.Unlock()
	if calls != 2 {
		t.Fatalf("分页请求次数 = %d, want 2", calls)
	}
}

// TestClientDynamicResourcesDeclined 覆盖 dynamic 清单不可加载。
func TestClientDynamicResourcesDeclined(t *testing.T) {
	entry := SkillEntry{
		URI:         "skill://dynamic-skill/SKILL.md",
		Frontmatter: Frontmatter{Name: "dynamic-skill", Description: "d", Fields: map[string]any{"name": "dynamic-skill", "description": "d"}},
		Resources:   SkillResources{Dynamic: true, present: true},
	}
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            map[string][]byte{},
		declared:         true,
		declareResources: true,
	}
	audit := &recordingAudit{}
	client := newTestClient(t, srv, Options{Audit: audit})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if len(client.Skills()) != 1 {
		t.Fatal("dynamic 技能应可被列出")
	}
	if _, ok := client.LoadSkill(context.Background(), "chess-team:dynamic-skill"); ok {
		t.Fatal("dynamic 技能不得加载")
	}
	if _, ok := audit.find(AuditEventDenied, AuditOutcomeDenied); !ok {
		t.Fatal("动态技能拒绝应记录审计")
	}
}

// TestClientDirectoryReadUnsupported 覆盖未声明 directoryRead 时不调用目录读。
func TestClientDirectoryReadUnsupported(t *testing.T) {
	entry, files := newTestSkill("eta", "H", nil, "# H\n", nil)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
		directoryRead:    false,
	}
	client := newTestClient(t, srv, Options{})
	if _, err := client.DirectoryRead(context.Background(), "skill://eta"); !errors.Is(err, ErrDirectoryReadUnsupported) {
		t.Fatalf("未声明 directoryRead 时应返回 ErrDirectoryReadUnsupported，实际 %v", err)
	}
}

// TestClientListFailureFallsBackToLocal 覆盖远端失败时本地技能不受影响。
func TestClientListFailureFallsBackToLocal(t *testing.T) {
	workspace := t.TempDir()
	writeLocalSkill(t, workspace, "local-only", "本地技能")
	loader := localskills.NewSkillsLoader(workspace, "", "")
	localCount := len(loader.ListSkills())

	srv := &testSkillsServer{
		entries:          nil,
		files:            map[string][]byte{},
		declared:         true,
		declareResources: true,
		listErr:          &jsonrpc.Error{Code: jsonrpc.CodeInternalError, Message: "boom"},
	}
	client := newTestClient(t, srv, Options{})
	loader.SetRemoteSources([]localskills.RemoteSource{client}, true)

	if len(loader.ListSkills()) != localCount {
		t.Fatalf("远端失败时本地技能目录不应变化：want %d got %d", localCount, len(loader.ListSkills()))
	}
	if _, ok := loader.LoadSkill("local-only"); !ok {
		t.Fatal("远端失败时本地技能仍应可加载")
	}
}

// denyApprover 始终拒绝。
type denyApprover struct{}

func (denyApprover) Approve(context.Context, ApprovalRequest) (ApprovalOutcome, error) {
	return ApprovalOutcome{Allowed: false, Reason: "测试拒绝"}, nil
}

// recordingApprover 记录审批请求并返回固定审批/租约 ID（用于审计对齐测试）。
type recordingApprover struct {
	mu      sync.Mutex
	request ApprovalRequest
}

func (a *recordingApprover) Approve(_ context.Context, req ApprovalRequest) (ApprovalOutcome, error) {
	a.mu.Lock()
	a.request = req
	a.mu.Unlock()
	return ApprovalOutcome{
		Allowed:    true,
		ApprovalID: "approval-1",
		LeaseID:    "lease-1",
		Reason:     "测试放行",
	}, nil
}

// TestClientApprovalAllowedAudit 覆盖 require_approval=true 的放行路径：
// 审批请求绑定 URI/digest/完整清单，加载审计带 approval_id/lease_id。
func TestClientApprovalAllowedAudit(t *testing.T) {
	entry, files := newTestSkill(
		"approved-skill",
		"审批放行技能",
		nil,
		"# Approved\n\nbody\n",
		map[string]string{"references/note.md": "# note\n"},
	)
	srv := &testSkillsServer{
		entries:          []SkillEntry{entry},
		files:            files,
		declared:         true,
		declareResources: true,
	}
	audit := &recordingAudit{}
	approver := &recordingApprover{}
	client := newTestClient(t, srv, Options{
		Audit:           audit,
		RequireApproval: true,
		Approver:        approver,
		Caller:          "agent-workspace",
	})
	if err := client.Refresh(context.Background()); err != nil {
		t.Fatalf("Refresh 失败: %v", err)
	}
	if _, ok := client.LoadSkill(context.Background(), "chess-team:approved-skill"); !ok {
		t.Fatal("审批放行后应加载成功")
	}

	approver.mu.Lock()
	request := approver.request
	approver.mu.Unlock()
	if request.URI != "skill://approved-skill/SKILL.md" {
		t.Fatalf("审批请求 URI 错误: %q", request.URI)
	}
	if request.Digest == "" || request.Digest != entry.Resources.Entries[0].Digest {
		t.Fatalf("审批请求未绑定 SKILL.md digest: %q", request.Digest)
	}
	if len(request.Resources) != 2 {
		t.Fatalf("审批请求应绑定完整文件清单，实际 %d 项", len(request.Resources))
	}
	if request.Name != "chess-team:approved-skill" {
		t.Fatalf("审批请求技能名错误: %q", request.Name)
	}

	loadEvent, ok := audit.find(AuditEventLoad, AuditOutcomeOK)
	if !ok {
		t.Fatal("缺少加载成功审计")
	}
	if loadEvent.ApprovalID != "approval-1" || loadEvent.LeaseID != "lease-1" ||
		loadEvent.AccessDecision != accessDecisionAllow {
		t.Fatalf("加载审计未与 WS5 审批/租约对齐: %#v", loadEvent)
	}
}

// writeLocalSkill 在工作区写一个最小的本地技能（用于验证与本地 Skills 合并）。
func writeLocalSkill(t *testing.T, workspace, name, description string) {
	t.Helper()
	dir := filepath.Join(workspace, "skills", name)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatalf("创建本地技能目录失败: %v", err)
	}
	content := "---\nname: " + name + "\ndescription: " + description + "\n---\n\n# " + name + "\n\nbody\n"
	if err := os.WriteFile(filepath.Join(dir, "SKILL.md"), []byte(content), 0o644); err != nil {
		t.Fatalf("写入本地技能失败: %v", err)
	}
}
