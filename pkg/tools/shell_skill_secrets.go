package tools

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"sort"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/rlds/chagent/pkg/logger"
	toolshared "github.com/rlds/chagent/pkg/tools/shared"
)

const (
	skillManifestAPIVersion  = "mole.secrets/v1"
	secretRedactionMask      = "[已脱敏]"
	defaultSecretEnvironment = "prod"
)

var (
	skillManifestFileNames = []string{"skill.manifest.yaml", "skill.manifest.yml"}
	envKeyNamePattern      = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)
)

// SkillSecretRequest 是 exec 运行器向密钥解析器发起的请求。
// 只包含 manifest 声明的键名，不包含任何密钥值。
type SkillSecretRequest struct {
	SkillName   string
	Environment string
	Scopes      []string
	RequiredEnv []string
	OptionalEnv []string
	SessionID   string
}

// SkillSecretResolver 按 manifest 解析当前技能所需密钥。
// 返回值仅允许用于子进程环境变量，不得写入日志或工具结果。
type SkillSecretResolver func(ctx context.Context, req SkillSecretRequest) (map[string]string, error)

type skillSecretResolverHolder struct {
	fn SkillSecretResolver
}

// SetSkillSecretResolver 注入宿主侧密钥解析器；nil 表示未启用自动注入。
func (t *ExecTool) SetSkillSecretResolver(resolver SkillSecretResolver) {
	if t == nil {
		return
	}
	if resolver == nil {
		t.skillSecretResolver.Store(nil)
		return
	}
	t.skillSecretResolver.Store(&skillSecretResolverHolder{fn: resolver})
}

func (t *ExecTool) getSkillSecretResolver() SkillSecretResolver {
	if t == nil {
		return nil
	}
	holder := t.skillSecretResolver.Load()
	if holder == nil {
		return nil
	}
	return holder.fn
}

// SetSkillSecretResolver 显式转发给内部 ExecTool（exec_program 与 exec 共用注入语义）。
func (t *ExecProgramTool) SetSkillSecretResolver(resolver SkillSecretResolver) {
	if t == nil || t.inner == nil {
		return
	}
	t.inner.SetSkillSecretResolver(resolver)
}

// yamlStringOrList 兼容 scopes 写成单个字符串或字符串列表。
type yamlStringOrList []string

func (s *yamlStringOrList) UnmarshalYAML(node *yaml.Node) error {
	switch node.Kind {
	case yaml.ScalarNode:
		var one string
		if err := node.Decode(&one); err != nil {
			return err
		}
		if strings.TrimSpace(one) != "" {
			*s = []string{one}
		}
		return nil
	case yaml.SequenceNode:
		var list []string
		if err := node.Decode(&list); err != nil {
			return err
		}
		*s = list
		return nil
	case 0:
		return nil
	default:
		return fmt.Errorf("scopes 必须是字符串或字符串列表")
	}
}

type skillManifestSpec struct {
	APIVersion  string `yaml:"apiVersion"`
	Name        string `yaml:"name"`
	SecretScope string `yaml:"secret_scope"`
	Secrets     struct {
		Scopes      yamlStringOrList `yaml:"scopes"`
		Environment string           `yaml:"environment"`
	} `yaml:"secrets"`
	RequiredEnv []string `yaml:"required_env"`
	OptionalEnv []string `yaml:"optional_env"`
}

// loadSkillManifest 读取技能根目录的 skill.manifest.yaml/yml 并校验声明。
func loadSkillManifest(skillRoot string) (*skillManifestSpec, string, error) {
	var (
		data []byte
		path string
		err  error
	)
	for _, name := range skillManifestFileNames {
		candidate := filepath.Join(skillRoot, name)
		data, err = os.ReadFile(candidate)
		if err == nil {
			path = candidate
			break
		}
		if !errors.Is(err, os.ErrNotExist) {
			return nil, candidate, fmt.Errorf("读取失败：%w", err)
		}
	}
	if path == "" {
		return nil, "", errors.New("未找到 skill.manifest.yaml")
	}

	var raw skillManifestSpec
	decoder := yaml.NewDecoder(bytes.NewReader(data))
	if err := decoder.Decode(&raw); err != nil {
		return nil, path, fmt.Errorf("解析 YAML 失败：%w", err)
	}
	spec, err := normalizeSkillManifest(raw)
	if err != nil {
		return nil, path, err
	}
	return spec, path, nil
}

func normalizeSkillManifest(raw skillManifestSpec) (*skillManifestSpec, error) {
	spec := &skillManifestSpec{
		APIVersion:  strings.TrimSpace(raw.APIVersion),
		Name:        strings.TrimSpace(raw.Name),
		SecretScope: strings.TrimSpace(raw.SecretScope),
	}
	if spec.APIVersion != skillManifestAPIVersion {
		return nil, fmt.Errorf("不支持的 apiVersion：%q（需要 %s）", spec.APIVersion, skillManifestAPIVersion)
	}
	if spec.Name == "" {
		return nil, errors.New("manifest 缺少 name")
	}

	spec.Secrets.Environment = strings.TrimSpace(raw.Secrets.Environment)
	if spec.Secrets.Environment == "" {
		spec.Secrets.Environment = strings.TrimSpace(os.Getenv("MOLE_SECRET_ENVIRONMENT"))
	}
	if spec.Secrets.Environment == "" {
		spec.Secrets.Environment = defaultSecretEnvironment
	}

	scopes := make([]string, 0, len(raw.Secrets.Scopes)+1)
	seenScopes := make(map[string]struct{})
	addScope := func(scope string) {
		scope = strings.TrimSpace(scope)
		if scope == "" {
			return
		}
		if _, exists := seenScopes[scope]; exists {
			return
		}
		seenScopes[scope] = struct{}{}
		scopes = append(scopes, scope)
	}
	for _, scope := range raw.Secrets.Scopes {
		addScope(scope)
	}
	// 兼容旧 manifest 的顶层 secret_scope；未声明时按技能名生成专用 scope。
	if len(scopes) == 0 && spec.SecretScope != "" {
		addScope(spec.SecretScope)
	}
	if len(scopes) == 0 {
		addScope("skill:" + spec.Name)
	}
	spec.Secrets.Scopes = scopes

	required, err := normalizeEnvKeys(raw.RequiredEnv, "required_env")
	if err != nil {
		return nil, err
	}
	optional, err := normalizeEnvKeys(raw.OptionalEnv, "optional_env")
	if err != nil {
		return nil, err
	}
	requiredSet := make(map[string]struct{}, len(required))
	for _, key := range required {
		requiredSet[key] = struct{}{}
	}
	filteredOptional := make([]string, 0, len(optional))
	for _, key := range optional {
		if _, alreadyRequired := requiredSet[key]; alreadyRequired {
			continue
		}
		filteredOptional = append(filteredOptional, key)
	}
	spec.RequiredEnv = required
	spec.OptionalEnv = filteredOptional
	return spec, nil
}

func normalizeEnvKeys(raw []string, field string) ([]string, error) {
	keys := make([]string, 0, len(raw))
	seen := make(map[string]struct{}, len(raw))
	for _, item := range raw {
		key := strings.TrimSpace(item)
		if key == "" {
			continue
		}
		if !envKeyNamePattern.MatchString(key) {
			return nil, fmt.Errorf("%s 含非法环境变量名：%q", field, key)
		}
		if _, exists := seen[key]; exists {
			continue
		}
		seen[key] = struct{}{}
		keys = append(keys, key)
	}
	return keys, nil
}

// injectSkillSecrets 在执行前为命中技能 manifest 的命令准备子进程环境。
// 返回本次实际注入的敏感值，用于对 stdout/stderr 统一脱敏。
func (t *ExecTool) injectSkillSecrets(ctx context.Context, cmd *exec.Cmd) ([]string, error) {
	if t == nil || cmd == nil || strings.TrimSpace(t.workingDir) == "" {
		return nil, nil
	}
	skillRoots, err := t.referencedSkillRoots(cmd)
	if err != nil {
		return nil, err
	}
	if len(skillRoots) == 0 {
		return nil, nil
	}
	if len(skillRoots) > 1 {
		return nil, errors.New("命令同时引用多个技能，无法确定密钥注入范围")
	}
	skillRoot := skillRoots[0]

	spec, manifestPath, err := loadSkillManifest(skillRoot)
	if err != nil {
		return nil, fmt.Errorf("读取技能密钥声明失败（%s）：%w", manifestPath, err)
	}
	// 没有必填项时不访问密钥库；可选项只在确实需要解析密钥时一并返回。
	if len(spec.RequiredEnv) == 0 {
		return nil, nil
	}

	baseEnv := cmd.Environ()
	envMap := envMapFromSlice(baseEnv)
	requiredPresent := true
	for _, key := range spec.RequiredEnv {
		if strings.TrimSpace(envMap[key]) == "" {
			requiredPresent = false
			break
		}
	}
	if requiredPresent {
		return nil, nil
	}

	resolver := t.getSkillSecretResolver()
	if resolver == nil {
		return nil, fmt.Errorf(
			"技能 %s 缺少必需环境变量 %s；当前未建立可用的密钥解析连接（请启用 commonMCP）",
			spec.Name, strings.Join(missingEnvKeys(spec.RequiredEnv, envMap), "、"),
		)
	}

	req := SkillSecretRequest{
		SkillName:   spec.Name,
		Environment: spec.Secrets.Environment,
		Scopes:      append([]string(nil), spec.Secrets.Scopes...),
		RequiredEnv: append([]string(nil), spec.RequiredEnv...),
		OptionalEnv: append([]string(nil), spec.OptionalEnv...),
		SessionID:   toolshared.ToolSessionKey(ctx),
	}
	resolved, err := resolver(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("技能 %s 密钥解析失败：%w", spec.Name, err)
	}

	injectedKeys := make([]string, 0, len(spec.RequiredEnv)+len(spec.OptionalEnv))
	redactValues := make([]string, 0, len(spec.RequiredEnv)+len(spec.OptionalEnv))
	requiredSet := make(map[string]struct{}, len(spec.RequiredEnv))
	for _, key := range spec.RequiredEnv {
		requiredSet[key] = struct{}{}
	}
	declaredKeys := make([]string, 0, len(spec.RequiredEnv)+len(spec.OptionalEnv))
	declaredKeys = append(declaredKeys, spec.RequiredEnv...)
	declaredKeys = append(declaredKeys, spec.OptionalEnv...)
	for _, key := range declaredKeys {
		// 只接受 manifest 声明的键，忽略解析器返回的额外字段。
		value, ok := resolved[key]
		if !ok || strings.TrimSpace(value) == "" {
			continue
		}
		if strings.IndexByte(value, 0) >= 0 {
			return nil, fmt.Errorf("技能 %s 的密钥 %s 含非法 NUL 字符", spec.Name, key)
		}
		if strings.TrimSpace(envMap[key]) != "" {
			// 调用方已显式提供的环境变量优先，避免覆盖本地测试/注入值。
			continue
		}
		envMap[key] = value
		injectedKeys = append(injectedKeys, key)
		_, required := requiredSet[key]
		if required || envKeyLooksSensitive(key) {
			redactValues = append(redactValues, value)
		}
	}

	missing := missingEnvKeys(spec.RequiredEnv, envMap)
	if len(missing) > 0 {
		return nil, fmt.Errorf(
			"技能 %s 的密钥未就绪：缺少 %s（environment=%s，scopes=%s）；请在 Mole 密钥管理页配置后重试",
			spec.Name, strings.Join(missing, "、"), spec.Secrets.Environment,
			strings.Join(spec.Secrets.Scopes, ","),
		)
	}
	if len(injectedKeys) == 0 {
		return nil, nil
	}

	cmd.Env = envSliceFromMap(envMap)
	logger.InfoCF("skill-secrets", "exec 已按 manifest 注入技能密钥", map[string]any{
		"skill":       spec.Name,
		"environment": spec.Secrets.Environment,
		"scopes":      spec.Secrets.Scopes,
		"keys":        injectedKeys,
	})
	return redactValues, nil
}

// referencedSkillRoots 从命令参数中解析真实存在且位于工作区 skills/ 下的技能文件，
// 返回对应的技能根目录集合。普通命令、无 manifest 或未引用技能文件的调用不会命中。
func (t *ExecTool) referencedSkillRoots(cmd *exec.Cmd) ([]string, error) {
	workspace := strings.TrimSpace(t.workingDir)
	if workspace == "" {
		return nil, nil
	}
	workspaceAbs, err := filepath.Abs(workspace)
	if err != nil {
		return nil, nil
	}
	workspaceReal := workspaceAbs
	if resolved, err := filepath.EvalSymlinks(workspaceAbs); err == nil {
		workspaceReal = resolved
	}
	skillsRoot := filepath.Join(workspaceReal, "skills")
	skillsRootReal := skillsRoot
	if resolved, err := filepath.EvalSymlinks(skillsRoot); err == nil {
		skillsRootReal = resolved
	}

	cwd := strings.TrimSpace(cmd.Dir)
	if cwd == "" {
		if wd, err := os.Getwd(); err == nil {
			cwd = wd
		}
	}
	if cwd == "" {
		return nil, nil
	}
	cwdAbs, err := filepath.Abs(cwd)
	if err != nil {
		return nil, nil
	}
	cwdReal := cwdAbs
	if resolved, err := filepath.EvalSymlinks(cwdAbs); err == nil {
		cwdReal = resolved
	}
	// 只对在工作区内执行的命令考虑注入，防止借用其他目录触发密钥读取。
	if !isWithinWorkspacePath(cwdReal, workspaceReal) {
		return nil, nil
	}

	roots := make(map[string]struct{})
	for _, token := range commandPathTokens(cmd.Args) {
		candidate := token
		if !filepath.IsAbs(candidate) {
			candidate = filepath.Join(cwdReal, candidate)
		}
		candidate = filepath.Clean(candidate)
		info, err := os.Stat(candidate)
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		realPath, err := filepath.EvalSymlinks(candidate)
		if err != nil || !isWithinWorkspacePath(realPath, skillsRootReal) {
			continue
		}
		if root, ok := findSkillRootForFile(realPath, skillsRootReal); ok {
			roots[root] = struct{}{}
		}
	}
	if len(roots) == 0 {
		return nil, nil
	}
	out := make([]string, 0, len(roots))
	for root := range roots {
		out = append(out, root)
	}
	sort.Strings(out)
	return out, nil
}

func findSkillRootForFile(realFile, skillsRootReal string) (string, bool) {
	dir := filepath.Dir(realFile)
	for dir != skillsRootReal {
		if !isWithinWorkspacePath(dir, skillsRootReal) {
			return "", false
		}
		for _, name := range skillManifestFileNames {
			info, err := os.Stat(filepath.Join(dir, name))
			if err == nil && info.Mode().IsRegular() {
				return dir, true
			}
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", false
		}
		dir = parent
	}
	return "", false
}

// commandPathTokens 从结构化 argv 或 shell 命令字符串中提取可能的路径候选。
// 这里只做保守提取，后续还会通过真实文件、工作区与 skills/ 边界校验。
func commandPathTokens(args []string) []string {
	rawTokens := make([]string, 0, len(args)*4)
	for _, arg := range args {
		arg = strings.TrimSpace(arg)
		if arg == "" {
			continue
		}
		rawTokens = append(rawTokens, arg)
		if strings.ContainsAny(arg, " \t\r\n") {
			rawTokens = append(rawTokens, strings.Fields(arg)...)
		}
	}
	out := make([]string, 0, len(rawTokens))
	for _, raw := range rawTokens {
		if token := cleanCommandPathToken(raw); token != "" {
			out = append(out, token)
		}
	}
	return out
}

func cleanCommandPathToken(token string) string {
	trimSet := "\"'`()[]{}<>;|&,"
	token = strings.TrimSpace(token)
	token = strings.Trim(token, trimSet)
	if token == "" || strings.Contains(token, "://") {
		return ""
	}
	// 支持 --config=skills/x/script.py 与 VAR=skills/x/script.py 形式。
	if idx := strings.IndexByte(token, '='); idx > 0 {
		rhs := strings.Trim(token[idx+1:], trimSet)
		if rhs != "" {
			token = rhs
		}
	}
	token = strings.Trim(token, trimSet)
	// 去掉 JSON/自然语言尾部标点，保留 Windows 盘符中的冒号。
	token = strings.TrimRight(token, ":")
	if token == "" || strings.HasPrefix(token, "-") || strings.HasPrefix(token, "$") {
		return ""
	}
	return token
}

func envMapFromSlice(env []string) map[string]string {
	out := make(map[string]string, len(env))
	for _, item := range env {
		idx := strings.IndexByte(item, '=')
		if idx <= 0 {
			continue
		}
		out[item[:idx]] = item[idx+1:]
	}
	return out
}

func envSliceFromMap(env map[string]string) []string {
	keys := make([]string, 0, len(env))
	for key := range env {
		keys = append(keys, key)
	}
	sort.Strings(keys)
	out := make([]string, 0, len(keys))
	for _, key := range keys {
		out = append(out, key+"="+env[key])
	}
	return out
}

func missingEnvKeys(keys []string, env map[string]string) []string {
	var missing []string
	for _, key := range keys {
		if strings.TrimSpace(env[key]) == "" {
			missing = append(missing, key)
		}
	}
	return missing
}

func envKeyLooksSensitive(key string) bool {
	upper := strings.ToUpper(strings.TrimSpace(key))
	for _, marker := range []string{
		"TOKEN", "SECRET", "PASSWORD", "PASSWD", "CREDENTIAL",
		"API_KEY", "ACCESS_KEY", "PRIVATE_KEY", "AUTH", "COOKIE", "SESSION_KEY",
	} {
		if strings.Contains(upper, marker) {
			return true
		}
	}
	return false
}

// redactSensitiveValues 用固定占位符替换已注入的敏感值，避免子进程输出回显密钥。
func redactSensitiveValues(text string, values []string) string {
	if text == "" || len(values) == 0 {
		return text
	}
	ordered := make([]string, 0, len(values))
	seen := make(map[string]struct{}, len(values))
	for _, value := range values {
		if value == "" {
			continue
		}
		if _, exists := seen[value]; exists {
			continue
		}
		seen[value] = struct{}{}
		ordered = append(ordered, value)
	}
	// 先替换更长的值，避免短值是长值子串时只留下部分明文。
	sort.Slice(ordered, func(i, j int) bool { return len(ordered[i]) > len(ordered[j]) })
	for _, value := range ordered {
		text = strings.ReplaceAll(text, value, secretRedactionMask)
	}
	return text
}
