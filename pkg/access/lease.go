// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package access

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// 租约作用域。
const (
	// LeaseScopeOnce 一次性：用完即删（max_uses 强制为 1）。
	LeaseScopeOnce = "once"
	// LeaseScopeTurn 绑定单个回合（TurnID 变化即失效）。
	LeaseScopeTurn = "turn"
	// LeaseScopeSession 绑定会话（会话结束/超时/策略版本变化即失效）。
	LeaseScopeSession = "session"
	// LeaseScopeTTL 纯时效租约（到期失效）。
	LeaseScopeTTL = "ttl"
)

// Lease 是 Server 签发的短时授权租约（PEP 侧只校验，不签发）。
//
// 不变量：
//   - 每次使用前校验签名、agent/session/turn 绑定、资源/操作包含、
//     未过期、未撤销、参数摘要匹配；
//   - scope=once 的租约最多使用一次；scope=turn/session 绑定对应标识；
//   - 签名覆盖除 Used/Revoked/Signature 外的全部字段，任何字段被篡改都会失败关闭。
type Lease struct {
	ID         string   `json:"id"`
	RequestID  string   `json:"request_id,omitempty"`
	AgentID    string   `json:"agent_id,omitempty"`
	SessionKey string   `json:"session_key,omitempty"`
	TurnID     string   `json:"turn_id,omitempty"`
	Resource   Resource `json:"resource"`
	Ops        []Op     `json:"ops"`
	// Scope 取值 once|turn|session|ttl；空值按 ttl 处理。
	Scope string `json:"scope,omitempty"`
	// MaxUses 是最大使用次数：0 且 scope!=once 表示到期前不限制。
	MaxUses int `json:"max_uses,omitempty"`
	// Used 由 chagent 本地维护（不参与签名）。
	Used int `json:"used,omitempty"`
	// ExpiresAt 是过期时间（UTC）。
	ExpiresAt time.Time `json:"expires_at"`
	// ArgsDigest 可选：绑定具体参数摘要（sha256:<hex>），非空时执行前必须一致。
	ArgsDigest string `json:"args_digest,omitempty"`
	// IssuedBy 是签发人（审计展示）。
	IssuedBy string `json:"issued_by,omitempty"`
	// Revision 是签发时的策略版本（chagent 侧版本变化即失效）。
	Revision int64 `json:"revision,omitempty"`
	// Signature 是 HMAC-SHA256(payload, lease_key) 的 base64。
	Signature string `json:"signature"`
	// Revoked 仅用于本地快照展示（撤销即从存储删除）。
	Revoked bool `json:"revoked,omitempty"`
}

// leaseSigningDoc 是签名的规范化载荷。
type leaseSigningDoc struct {
	ID         string   `json:"id"`
	RequestID  string   `json:"request_id,omitempty"`
	AgentID    string   `json:"agent_id,omitempty"`
	SessionKey string   `json:"session_key,omitempty"`
	TurnID     string   `json:"turn_id,omitempty"`
	Resource   Resource `json:"resource"`
	Ops        []Op     `json:"ops"`
	Scope      string   `json:"scope,omitempty"`
	MaxUses    int      `json:"max_uses,omitempty"`
	ExpiresAt  string   `json:"expires_at"`
	ArgsDigest string   `json:"args_digest,omitempty"`
	IssuedBy   string   `json:"issued_by,omitempty"`
	Revision   int64    `json:"revision,omitempty"`
}

// leaseSigningPayload 返回租约的规范化签名载荷。
func leaseSigningPayload(lease *Lease) ([]byte, error) {
	if lease == nil {
		return nil, fmt.Errorf("%w：租约为空", ErrLeaseInvalid)
	}
	ops := make([]Op, len(lease.Ops))
	copy(ops, lease.Ops)
	sort.Slice(ops, func(i, j int) bool { return ops[i] < ops[j] })
	expires := lease.ExpiresAt
	if expires.IsZero() {
		return nil, fmt.Errorf("%w：租约缺少 expires_at", ErrLeaseInvalid)
	}
	doc := leaseSigningDoc{
		ID:         lease.ID,
		RequestID:  lease.RequestID,
		AgentID:    lease.AgentID,
		SessionKey: lease.SessionKey,
		TurnID:     lease.TurnID,
		Resource:   lease.Resource,
		Ops:        ops,
		Scope:      strings.ToLower(strings.TrimSpace(lease.Scope)),
		MaxUses:    lease.MaxUses,
		ExpiresAt:  expires.UTC().Format(time.RFC3339Nano),
		ArgsDigest: lease.ArgsDigest,
		IssuedBy:   lease.IssuedBy,
		Revision:   lease.Revision,
	}
	return json.Marshal(doc)
}

// SignLease 用 HMAC-SHA256 给租约签名（Server 侧/测试使用）。
func SignLease(lease *Lease, key []byte) (string, error) {
	if len(key) == 0 {
		return "", fmt.Errorf("%w：缺少租约签名密钥", ErrLeaseInvalid)
	}
	payload, err := leaseSigningPayload(lease)
	if err != nil {
		return "", err
	}
	mac := hmac.New(sha256.New, key)
	_, _ = mac.Write(payload)
	return base64.StdEncoding.EncodeToString(mac.Sum(nil)), nil
}

// VerifyLease 校验租约签名。
func VerifyLease(lease *Lease, key []byte) error {
	if lease == nil {
		return fmt.Errorf("%w：租约为空", ErrLeaseInvalid)
	}
	if len(key) == 0 {
		return fmt.Errorf("%w：未配置 security.approval.lease_key", ErrLeaseInvalid)
	}
	if strings.TrimSpace(lease.Signature) == "" {
		return fmt.Errorf("%w：缺少签名", ErrLeaseInvalid)
	}
	expected, err := SignLease(lease, key)
	if err != nil {
		return err
	}
	provided, decodeErr := base64.StdEncoding.DecodeString(lease.Signature)
	if decodeErr != nil {
		return fmt.Errorf("%w：签名格式错误", ErrLeaseInvalid)
	}
	expectedBytes, _ := base64.StdEncoding.DecodeString(expected)
	if !hmac.Equal(provided, expectedBytes) {
		return fmt.Errorf("%w：签名校验失败", ErrLeaseInvalid)
	}
	return nil
}

// LeaseStore 是租约存储与校验器（并发安全）。
type LeaseStore struct {
	mu       sync.Mutex
	key      []byte
	maxTTL   time.Duration
	revision int64
	leases   map[string]Lease
	now      func() time.Time
}

// NewLeaseStore 创建租约存储；key 为空表示未配置签名密钥（拒绝一切租约）。
func NewLeaseStore(key []byte, now func() time.Time) *LeaseStore {
	if now == nil {
		now = time.Now
	}
	return &LeaseStore{
		key:    append([]byte(nil), key...),
		leases: make(map[string]Lease),
		now:    now,
	}
}

// SetKey 替换签名密钥（配置热重载使用）。密钥变化会清空既有租约。
func (s *LeaseStore) SetKey(key []byte) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if hmac.Equal(s.key, key) {
		return
	}
	s.key = append([]byte(nil), key...)
	s.leases = make(map[string]Lease)
}

// SetMaxTTL 设置租约剩余时长上限；<=0 表示不限制。
func (s *LeaseStore) SetMaxTTL(maxTTL time.Duration) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.maxTTL = maxTTL
}

// SetRevision 更新策略版本；版本变化即失效全部租约。
func (s *LeaseStore) SetRevision(revision int64) {
	if s == nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.revision == revision {
		return
	}
	s.revision = revision
	cleared := len(s.leases)
	if cleared > 0 {
		s.leases = make(map[string]Lease)
		logPolicyWarning("策略版本变化，已失效全部租约", map[string]any{
			"revision": revision,
			"cleared":  cleared,
		})
	}
}

// Revision 返回当前策略版本。
func (s *LeaseStore) Revision() int64 {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.revision
}

// Install 校验并保存一条签名租约。签名/绑定/有效期非法时返回错误（失败关闭）。
func (s *LeaseStore) Install(lease Lease) error {
	if s == nil {
		return fmt.Errorf("%w：租约存储未初始化", ErrLeaseInvalid)
	}
	if err := ValidateResource(lease.Resource); err != nil {
		return err
	}
	if strings.TrimSpace(lease.ID) == "" {
		return fmt.Errorf("%w：缺少 lease_id", ErrLeaseInvalid)
	}
	if len(lease.Ops) == 0 {
		return fmt.Errorf("%w：租约缺少操作集", ErrLeaseInvalid)
	}
	for _, op := range lease.Ops {
		if !IsValidOp(lease.Resource.Kind, op) {
			return fmt.Errorf("%w：租约操作 %q 与资源类型不匹配", ErrLeaseInvalid, op)
		}
	}
	if lease.ExpiresAt.IsZero() {
		return fmt.Errorf("%w：租约缺少 expires_at", ErrLeaseInvalid)
	}
	now := s.now()
	if !now.Before(lease.ExpiresAt) {
		return fmt.Errorf("%w：租约已过期", ErrLeaseInvalid)
	}
	switch strings.ToLower(strings.TrimSpace(lease.Scope)) {
	case "", LeaseScopeOnce, LeaseScopeTurn, LeaseScopeSession, LeaseScopeTTL:
	default:
		return fmt.Errorf("%w：未知租约作用域 %q", ErrLeaseInvalid, lease.Scope)
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.key) == 0 {
		return fmt.Errorf("%w：未配置 security.approval.lease_key", ErrLeaseInvalid)
	}
	if err := VerifyLease(&lease, s.key); err != nil {
		return err
	}
	if s.revision != 0 && lease.Revision != 0 && lease.Revision != s.revision {
		return fmt.Errorf("%w：租约策略版本与当前版本不一致", ErrLeaseInvalid)
	}
	if s.maxTTL > 0 && lease.ExpiresAt.Sub(now) > s.maxTTL {
		return fmt.Errorf("%w：租约时长超过上限 %s", ErrLeaseInvalid, s.maxTTL)
	}
	lease.Used = 0
	lease.Revoked = false
	s.leases[lease.ID] = lease
	return nil
}

// CheckAndUse 查找匹配请求且有效的租约并原子消耗一次使用机会。
// 返回租约副本（含更新后的 Used）；无匹配时返回错误（失败关闭）。
func (s *LeaseStore) CheckAndUse(req Request) (*Lease, error) {
	if s == nil {
		return nil, ErrLeaseInvalid
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.key) == 0 {
		return nil, fmt.Errorf("%w：未配置 security.approval.lease_key", ErrLeaseInvalid)
	}
	now := s.now()
	var matchedID string
	for id, lease := range s.leases {
		if !now.Before(lease.ExpiresAt) {
			delete(s.leases, id)
			continue
		}
		if !leaseMatchesRequest(&lease, req) {
			continue
		}
		matchedID = id
		break
	}
	if matchedID == "" {
		return nil, fmt.Errorf("%w：无匹配授权租约", ErrLeaseInvalid)
	}
	lease := s.leases[matchedID]
	lease.Used++
	maxUses := lease.MaxUses
	if strings.EqualFold(strings.TrimSpace(lease.Scope), LeaseScopeOnce) {
		maxUses = 1
	}
	if maxUses > 0 && lease.Used >= maxUses {
		delete(s.leases, matchedID)
	} else {
		s.leases[matchedID] = lease
	}
	result := lease
	return &result, nil
}

// VerifyForRequest 重新校验一条已完成审批的租约（签名/策略版本/有效期/
// agent/session/资源/操作/参数摘要绑定），但不消耗使用次数。
//
// 用途：Broker 在交付 approve 决策时已完成 Install+CheckAndUse；调用方
// （如 T31-033 技能审批）在内容进入上下文前再独立复核一次，防止实现差异
// 或状态变化导致的“审批通过但租约已不适用”。
func (s *LeaseStore) VerifyForRequest(lease *Lease, req Request) error {
	if s == nil || lease == nil {
		return fmt.Errorf("%w：租约存储或租约为空", ErrLeaseInvalid)
	}
	s.mu.Lock()
	key := append([]byte(nil), s.key...)
	revision := s.revision
	maxTTL := s.maxTTL
	now := s.now()
	s.mu.Unlock()

	if len(key) == 0 {
		return fmt.Errorf("%w：未配置 security.approval.lease_key", ErrLeaseInvalid)
	}
	if err := VerifyLease(lease, key); err != nil {
		return err
	}
	if lease.ExpiresAt.IsZero() || !now.Before(lease.ExpiresAt) {
		return fmt.Errorf("%w：租约已过期", ErrLeaseInvalid)
	}
	if revision != 0 && lease.Revision != 0 && lease.Revision != revision {
		return fmt.Errorf("%w：租约策略版本与当前版本不一致", ErrLeaseInvalid)
	}
	if maxTTL > 0 && lease.ExpiresAt.Sub(now) > maxTTL {
		return fmt.Errorf("%w：租约时长超过上限 %s", ErrLeaseInvalid, maxTTL)
	}
	if !leaseMatchesRequest(lease, req) {
		return fmt.Errorf("%w：租约与请求资源/操作/参数摘要不匹配", ErrLeaseInvalid)
	}
	return nil
}

// Get 返回指定租约的副本（不存在时返回 nil），用于判定后回溯资源/审计。
func (s *LeaseStore) Get(id string) *Lease {
	if s == nil {
		return nil
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	lease, ok := s.leases[id]
	if !ok {
		return nil
	}
	copied := lease
	return &copied
}

// Revoke 撤销指定租约，返回是否命中。
func (s *LeaseStore) Revoke(id string) bool {
	if s == nil {
		return false
	}
	id = strings.TrimSpace(id)
	if id == "" {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.leases[id]; !ok {
		return false
	}
	delete(s.leases, id)
	return true
}

// RevokeAll 撤销全部租约，返回撤销数量。
func (s *LeaseStore) RevokeAll() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	count := len(s.leases)
	s.leases = make(map[string]Lease)
	return count
}

// Count 返回当前有效租约数量。
func (s *LeaseStore) Count() int {
	if s == nil {
		return 0
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.leases)
}

// Snapshot 返回租约快照（审计/诊断使用）。
func (s *LeaseStore) Snapshot() []Lease {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]Lease, 0, len(s.leases))
	for _, lease := range s.leases {
		out = append(out, lease)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].ID < out[j].ID })
	return out
}

// leaseMatchesRequest 判断租约是否覆盖请求（绑定、资源、操作、参数摘要）。
func leaseMatchesRequest(lease *Lease, req Request) bool {
	if lease.Revoked {
		return false
	}
	if lease.AgentID != "" && req.AgentID != "" && lease.AgentID != req.AgentID {
		// 多 Server 部署下运行名带 server-key 前缀（如 online_<nickname>），
		// Server 租约使用纯昵称；仅接受“下划线后缀”等价，避免任意放宽。
		if !strings.HasSuffix(req.AgentID, "_"+lease.AgentID) {
			return false
		}
	}
	if lease.SessionKey != "" && req.SessionKey != "" && lease.SessionKey != req.SessionKey {
		return false
	}
	switch strings.ToLower(strings.TrimSpace(lease.Scope)) {
	case LeaseScopeTurn:
		if lease.TurnID != "" && req.TurnID != "" && lease.TurnID != req.TurnID {
			return false
		}
	case LeaseScopeSession:
		if lease.SessionKey != "" && req.SessionKey != "" && lease.SessionKey != req.SessionKey {
			return false
		}
	}
	if lease.ArgsDigest != "" && lease.ArgsDigest != req.ArgsDigest {
		// 租约绑定了参数摘要：请求必须携带且一致，否则无法证明参数未被替换。
		return false
	}
	if !leaseCoversOps(lease.Ops, req.Ops) {
		return false
	}
	return leaseCoversResource(lease.Resource, req.Resource)
}

// leaseCoversOps 报告租约操作集是否覆盖请求。
func leaseCoversOps(leased []Op, required []Op) bool {
	if len(required) == 0 {
		return false
	}
	for _, op := range required {
		found := false
		for _, leasedOp := range leased {
			if leasedOp == op {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// leaseCoversResource 报告租约资源是否覆盖请求资源。
func leaseCoversResource(leased, requested Resource) bool {
	if leased.Kind != requested.Kind {
		return false
	}
	switch leased.Kind {
	case KindFS:
		if strings.TrimSpace(leased.Path) == "" {
			return false
		}
		return IsWithin(requested.Path, leased.Path)
	case KindProc:
		if leased.Program == "" {
			return true
		}
		return leased.Program == requested.Program
	case KindMCP:
		if leased.Server != "" && !strings.EqualFold(leased.Server, requested.Server) {
			return false
		}
		if leased.Tool != "" && leased.Tool != requested.Tool {
			return false
		}
		return true
	case KindDesktop:
		if leased.Action != "" && !strings.EqualFold(leased.Action, requested.Action) {
			return false
		}
		if leased.App != "" && !strings.EqualFold(leased.App, requested.App) {
			return false
		}
		return true
	default:
		return false
	}
}
