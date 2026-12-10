#!/usr/bin/env bash
# =============================================================================
# 工具契约门禁（任务书 §11.3 / T-CROSS-01）
#
# 覆盖内容：
#   1) 工具集合契约（ToolContract）：默认注册 23 个、chess 运行期 22 个；
#   2) 工具定义 token 预算（ToolDefinitionTokenBudget）；
#   3) 恒注册内核工具（KernelToolsAlwaysRegistered）；
#   4) 旧工具键安全忽略 + WARN（pkg/config 的 RemovedTool）。
#
# 设计约束（与任务书 §3/§11 一致）：
#   - set -euo pipefail；任一步失败都会输出失败摘要并以非 0 退出；
#   - 使用临时目录 / 临时 HOME，不污染用户环境；Go 构建缓存可复用，保证可重复执行；
#   - 不使用 mock 启动开关，不依赖 server/client/模型等上游服务；
#   - 可在任意 worktree 中执行：仓库根由脚本自身目录推导，不依赖当前工作目录。
#
# 用法：
#   ./scripts/tool-contract.sh
#
# 可覆盖环境变量：
#   GATE_EVIDENCE_ROOT  证据根目录（默认 <repo>/build/gates）
#   GATE_EVIDENCE_DIR   直接指定证据目录（默认 $GATE_EVIDENCE_ROOT/<UTC>）
#   GATE_TEST_TIMEOUT   go test 超时（默认 600s）
#   GATE_KEEP_TMP=1     保留临时目录便于排查
#   GATE_GOCACHE        Go 构建缓存目录（默认沿用当前环境的 GOCACHE）
# =============================================================================
set -euo pipefail

# 由脚本自身位置推导仓库根，保证在 worktree 内直接执行也可用。
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

# ------------------------------ 参数与环境 ---------------------------------
UTC_STAMP="${GATE_UTC_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
EVIDENCE_ROOT="${GATE_EVIDENCE_ROOT:-$ROOT/build/gates}"
EVIDENCE_DIR="${GATE_EVIDENCE_DIR:-$EVIDENCE_ROOT/$UTC_STAMP}/tool-contract"
TEST_TIMEOUT="${GATE_TEST_TIMEOUT:-600s}"

mkdir -p "$EVIDENCE_DIR"

# 临时目录 + 临时 HOME：避免写入用户真实的 HOME/.chagent 等位置。
# 归一化 TMPDIR：去掉尾部斜杠，避免 mktemp 生成含 // 的路径。
# （部分测试断言 workspace 字符串，含 // 的路径会导致假失败。）
BASE_TMP="${TMPDIR:-/tmp}"
while [[ "$BASE_TMP" == */ ]]; do BASE_TMP="${BASE_TMP%/}"; done
GATE_TMP="$(mktemp -d "${BASE_TMP}/chagent-gate-tool-contract.XXXXXX")"
mkdir -p "$GATE_TMP/home" "$GATE_TMP/tmp"

# 在覆盖 HOME 之前取回 Go 环境的真实值，显式固定缓存路径：
#   - GOCACHE 固定后重复执行无需冷编译；
#   - GOMODCACHE/GOPATH 固定后不会因为临时 HOME 而重新下载依赖。
ORIG_GOCACHE="$(go env GOCACHE)"
ORIG_GOMODCACHE="$(go env GOMODCACHE)"
ORIG_GOPATH="$(go env GOPATH)"

export HOME="$GATE_TMP/home"
export TMPDIR="$GATE_TMP/tmp"
export GOCACHE="${GATE_GOCACHE:-$ORIG_GOCACHE}"
export GOMODCACHE="${GOMODCACHE:-$ORIG_GOMODCACHE}"
export GOPATH="${GOPATH:-$ORIG_GOPATH}"

cleanup() {
	if [[ "${GATE_KEEP_TMP:-0}" == "1" ]]; then
		echo "提示：临时目录已保留（GATE_KEEP_TMP=1）：$GATE_TMP"
	else
		rm -rf "$GATE_TMP"
	fi
}
trap cleanup EXIT

SUMMARY="$EVIDENCE_DIR/summary.txt"
: >"$SUMMARY"

FAILED_STEPS=()
PASS_COUNT=0

# ------------------------------ 通用函数 -----------------------------------

# 失败摘要：只挑关键行 + 末尾若干行，避免刷屏。
print_failure_summary() {
	local log="$1"
	echo "------ 失败摘要（${log}）------"
	grep -nE -- '(--- FAIL|^FAIL|panic:|fatal error|WARNING: DATA RACE|Error Trace|\.go:[0-9]+:)' "$log" | head -40 || true
	echo "------ 日志末尾 40 行 ------"
	tail -n 40 "$log" || true
	echo "------------------------------"
}

# 记录一步 go test 的结果。失败不立即退出，先汇总全部失败再统一退出。
run_case() {
	local name="$1"
	shift
	local log="$EVIDENCE_DIR/${name}.log"
	local rc=0

	echo ""
	echo "==> [$name] $*"
	"$@" >"$log" 2>&1 || rc=$?
	if [[ "$rc" -eq 0 ]]; then
		PASS_COUNT=$((PASS_COUNT + 1))
		echo "PASS ${name}（日志：${log}）"
		printf 'PASS\t%s\t%s\n' "$name" "$*" >>"$SUMMARY"
	else
		FAILED_STEPS+=("$name")
		echo "FAIL ${name}（exit=${rc}，日志：${log}）"
		print_failure_summary "$log"
		printf 'FAIL\texit=%d\t%s\t%s\n' "$rc" "$name" "$*" >>"$SUMMARY"
	fi
}

# 动态列出包内匹配的测试名；返回 2 表示列测试（编译）失败。
# 用法：match_tests <pkg> <ERE>
match_tests() {
	local pkg="$1"
	local pattern="$2"
	local raw=""
	if ! raw="$(go test "$pkg" -list '^Test' -count=1 2>&1)"; then
		printf '%s\n' "$raw" >&2
		return 2
	fi
	printf '%s\n' "$raw" | grep -E '^Test' | grep -E "$pattern" || true
	return 0
}

# 把多行测试名拼成 go test -run 使用的精确交替正则 ^(A|B|C)$。
build_run_regex() {
	local tests="$1"
	local joined=""
	joined="$(printf '%s\n' "$tests" | paste -sd'|' -)"
	printf '^(%s)$' "$joined"
}

# 环境信息落盘，便于证据复算。
write_env_info() {
	{
		echo "script: tool-contract.sh"
		echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "repo_root: $ROOT"
		echo "git_branch: $(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
		echo "git_head: $(git rev-parse HEAD 2>/dev/null || echo unknown)"
		echo "go_version: $(go version)"
		echo "goos_goarch: $(go env GOOS)/$(go env GOARCH)"
		echo "test_timeout: $TEST_TIMEOUT"
		echo "pattern_agent: $AGENT_PATTERN"
		echo "pattern_config: $CONFIG_PATTERN"
	} >"$EVIDENCE_DIR/env.txt"
}

# ------------------------------ 契约测试 -----------------------------------
# 契约测试是强门禁：匹配不到必须失败，避免“测试被改名/删除后脚本假绿”。
AGENT_PATTERN='ToolContract|ToolDefinitionTokenBudget|KernelTools|RemovedTool'
CONFIG_PATTERN='RemovedTool'

if ! command -v go >/dev/null 2>&1; then
	echo "FAIL：未找到 go 命令，无法运行工具契约门禁" >&2
	printf 'FAIL\tgo-not-found\n' >>"$SUMMARY"
	exit 1
fi

write_env_info

echo "工具契约门禁开始：仓库根=$ROOT"
echo "证据目录：$EVIDENCE_DIR"

AGENT_TEST_LIST="$(match_tests ./pkg/agent "$AGENT_PATTERN")" || {
	echo "FAIL：列取 ./pkg/agent 测试失败（编译错误？），详见上方输出" >&2
	printf 'FAIL\tlist-pkg-agent\n' >>"$SUMMARY"
	exit 1
}
if [[ -z "$AGENT_TEST_LIST" ]]; then
	# 契约测试缺失属于门禁失败（不允许静默跳过），并给出明确的排查提示。
	echo "FAIL：./pkg/agent 未匹配到契约测试（pattern: ${AGENT_PATTERN}）"
	echo "      请确认 tool_contract_test.go 仍在，或同步更新本脚本的 pattern。"
	printf 'FAIL\tno-contract-tests\tpattern=%s\n' "$AGENT_PATTERN" >>"$SUMMARY"
	FAILED_STEPS+=("agent-contract-tests-missing")
else
	echo ""
	echo "匹配到 ./pkg/agent 契约测试："
	printf '%s\n' "$AGENT_TEST_LIST" | sed 's/^/  - /'
	AGENT_RUN_REGEX="$(build_run_regex "$AGENT_TEST_LIST")"
	run_case "agent-tool-contract" go test ./pkg/agent -run "$AGENT_RUN_REGEX" -count=1 -timeout "$TEST_TIMEOUT" -v
fi

CONFIG_TEST_LIST="$(match_tests ./pkg/config "$CONFIG_PATTERN")" || {
	echo "FAIL：列取 ./pkg/config 测试失败（编译错误？），详见上方输出" >&2
	printf 'FAIL\tlist-pkg-config\n' >>"$SUMMARY"
	exit 1
}

if [[ -z "$CONFIG_TEST_LIST" ]]; then
	echo "FAIL：./pkg/config 未匹配到旧键 WARN 测试（pattern: ${CONFIG_PATTERN}）"
	printf 'FAIL\tno-removed-tool-tests\tpattern=%s\n' "$CONFIG_PATTERN" >>"$SUMMARY"
	FAILED_STEPS+=("config-removed-tool-tests-missing")
else
	CONFIG_RUN_REGEX="$(build_run_regex "$CONFIG_TEST_LIST")"
	echo ""
	echo "匹配到 ./pkg/config 旧键测试："
	printf '%s\n' "$CONFIG_TEST_LIST" | sed 's/^/  - /'
	run_case "config-removed-tool-keys" go test ./pkg/config -run "$CONFIG_RUN_REGEX" -count=1 -timeout "$TEST_TIMEOUT" -v
fi

# ------------------------------ 汇总 ---------------------------------------
TOTAL_STEPS=$((PASS_COUNT + ${#FAILED_STEPS[@]}))

{
	echo ""
	echo "==> 总计：${TOTAL_STEPS} 步，通过 ${PASS_COUNT}，失败 ${#FAILED_STEPS[@]}"
} >>"$SUMMARY"

echo ""
if [[ "${#FAILED_STEPS[@]}" -gt 0 ]]; then
	echo "工具契约门禁失败：${#FAILED_STEPS[@]}/$TOTAL_STEPS 步失败"
	for name in ${FAILED_STEPS[@]+"${FAILED_STEPS[@]}"}; do
		echo "  - $name"
	done
	echo "证据目录：$EVIDENCE_DIR"
	exit 1
fi

echo "工具契约门禁通过（$PASS_COUNT 步）"
echo "证据目录：$EVIDENCE_DIR"
exit 0