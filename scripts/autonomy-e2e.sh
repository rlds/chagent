#!/usr/bin/env bash
# =============================================================================
# 自主轮 / defer / 进展判定 E2E 门禁入口（任务书 §9 自主执行 / §11.3 自主断言 / T-CROSS-01）
#
# 覆盖内容（按测试名动态匹配，自动纳入新用例）：
#   1) 自主轮调度：AutonomySchedulesNextRound / 停止条件 / 轮次上限 / 用户停止；
#   2) defer 与下一轮延迟：NextAutonomyDelayUsesDeferAndRoundDelay、TaskUpdateDefer*；
#   3) 进展判定：TurnMadeProgressUsesMutatingTools、AdvanceAutonomyRoundProgress*、
#      TaskState 进度/轮次/阻塞阈值；
#   4) taskstate 存储与 session/memory 持久化相关用例。
#
# 匹配策略：
#   - 首选 ./pkg/agent（自主轮主体）；
#   - 同时动态匹配 ./pkg/taskstate、./pkg/tools/integration、./pkg/session、./pkg/memory；
#   - 若 ./pkg/agent 无匹配，回退执行整个 ./pkg/agent 测试包（任务书允许的“必要时
#     go test ./pkg/agent”），并在 summary 中标记 fallback。
#
# 设计约束：
#   - set -euo pipefail；失败输出摘要并以非 0 退出；
#   - 临时目录 / 临时 HOME；不依赖 server/client/模型等上游服务；
#   - 不使用 mock 启动开关；可在任意 worktree 中执行（仓库根由脚本自身目录推导）。
#
# 说明（已知限制）：
#   本脚本是“包级 E2E 入口”，覆盖进程内 agent loop 的自主轮/defer/进展判定。
#   真实进程 + 真实模型的自主轮验收属于任务书 §12（需本地 server/client 运行环境），
#   不在本门禁内启动上游服务；真实链路辅助入口见 scripts/agent-e2e-scenario.py。
#
# 用法：
#   ./scripts/autonomy-e2e.sh
#
# 可覆盖环境变量：
#   GATE_EVIDENCE_ROOT / GATE_EVIDENCE_DIR / GATE_TEST_TIMEOUT / GATE_KEEP_TMP / GATE_GOCACHE
#   AUTONOMY_PACKAGES  追加/覆盖动态匹配的包列表（空格分隔）
# =============================================================================
set -euo pipefail

# 由脚本自身位置推导仓库根。
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

# ------------------------------ 参数与环境 ---------------------------------
UTC_STAMP="${GATE_UTC_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
EVIDENCE_ROOT="${GATE_EVIDENCE_ROOT:-$ROOT/build/gates}"
EVIDENCE_DIR="${GATE_EVIDENCE_DIR:-$EVIDENCE_ROOT/$UTC_STAMP}/autonomy-e2e"
TEST_TIMEOUT="${GATE_TEST_TIMEOUT:-600s}"

# 除 ./pkg/agent 外，额外动态匹配的包（这些包无匹配时只 SKIP，不回退全包）。
DEFAULT_AUTONOMY_PACKAGES="./pkg/taskstate ./pkg/tools/integration ./pkg/session ./pkg/memory"
AUTONOMY_PACKAGES="${AUTONOMY_PACKAGES:-$DEFAULT_AUTONOMY_PACKAGES}"

mkdir -p "$EVIDENCE_DIR"

# 临时目录 + 临时 HOME；Go 缓存显式固定以便重复执行。
# 归一化 TMPDIR：去掉尾部斜杠，避免 mktemp 生成含 // 的路径。
# （部分测试断言 workspace 字符串，含 // 的路径会导致假失败。）
BASE_TMP="${TMPDIR:-/tmp}"
while [[ "$BASE_TMP" == */ ]]; do BASE_TMP="${BASE_TMP%/}"; done
GATE_TMP="$(mktemp -d "${BASE_TMP}/chagent-gate-autonomy.XXXXXX")"
mkdir -p "$GATE_TMP/home" "$GATE_TMP/tmp"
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
SKIP_COUNT=0
AGENT_FALLBACK=0

# ------------------------------ 通用函数 -----------------------------------

print_failure_summary() {
	local log="$1"
	echo "------ 失败摘要（${log}）------"
	grep -nE -- '(--- FAIL|^FAIL|panic:|fatal error|WARNING: DATA RACE|Error Trace|\.go:[0-9]+:)' "$log" | head -40 || true
	echo "------ 日志末尾 40 行 ------"
	tail -n 40 "$log" || true
	echo "------------------------------"
}

run_case() {
	local name="$1"
	shift
	local log="$EVIDENCE_DIR/${name}.log"
	local rc=0
	echo ""
	echo "==> [${name}] $*"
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

build_run_regex() {
	local tests="$1"
	local joined=""
	joined="$(printf '%s\n' "$tests" | paste -sd'|' -)"
	printf '^(%s)$' "$joined"
}

# 对额外包做动态匹配；无匹配输出 SKIP 提示，列测试失败按 FAIL。
run_dynamic_package() {
	local label="$1"
	local pkg="$2"
	local pattern="$3"
	local tests=""
	local list_rc=0

	echo ""
	echo "---- 动态匹配：${pkg}（pattern: ${pattern}）"
	tests="$(match_tests "$pkg" "$pattern")" || list_rc=$?
	if [[ "$list_rc" -eq 2 ]]; then
		FAILED_STEPS+=("${label}-list")
		echo "FAIL ${label}：列举 ${pkg} 测试失败（编译错误？）"
		printf 'FAIL\tlist-failed\t%s\n' "$label" >>"$SUMMARY"
		return 0
	fi
	if [[ -z "$tests" ]]; then
		SKIP_COUNT=$((SKIP_COUNT + 1))
		echo "SKIP ${label}：${pkg} 未匹配到 pattern '${pattern}' 的测试（可能尚未合入/命名变化）。"
		printf 'SKIP\t%s\tpattern=%s\n' "$label" "$pattern" >>"$SUMMARY"
		return 0
	fi
	local total
	total="$(printf '%s\n' "$tests" | wc -l | tr -d ' ')"
	echo "匹配到 ${total} 个测试（节选）："
	printf '%s\n' "$tests" | head -20 | sed 's/^/  - /'
	if [[ "$total" -gt 20 ]]; then
		echo "  ...（共 ${total} 个）"
	fi
	local regex
	regex="$(build_run_regex "$tests")"
	run_case "$label" go test "$pkg" -run "$regex" -count=1 -timeout "$TEST_TIMEOUT" -v
}

write_env_info() {
	{
		echo "script: autonomy-e2e.sh"
		echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "repo_root: $ROOT"
		echo "git_branch: $(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
		echo "git_head: $(git rev-parse HEAD 2>/dev/null || echo unknown)"
		echo "go_version: $(go version)"
		echo "goos_goarch: $(go env GOOS)/$(go env GOARCH)"
		echo "test_timeout: $TEST_TIMEOUT"
		echo "extra_packages: $AUTONOMY_PACKAGES"
	} >"$EVIDENCE_DIR/env.txt"
}

# ------------------------------ 执行 ---------------------------------------
if ! command -v go >/dev/null 2>&1; then
	echo "FAIL：未找到 go 命令，无法运行自主轮门禁" >&2
	printf 'FAIL\tgo-not-found\n' >>"$SUMMARY"
	exit 1
fi

write_env_info

echo "自主轮/defer/进展判定门禁开始：仓库根=$ROOT"
echo "证据目录：$EVIDENCE_DIR"

AGENT_PATTERN='Autonomy|Defer|Progress|TaskState'
AGENT_TESTS=""
AGENT_LIST_RC=0
echo ""
echo "---- 动态匹配：./pkg/agent（pattern: ${AGENT_PATTERN}）"
AGENT_TESTS="$(match_tests ./pkg/agent "$AGENT_PATTERN")" || AGENT_LIST_RC=$?

if [[ "$AGENT_LIST_RC" -eq 2 ]]; then
	FAILED_STEPS+=("agent-autonomy-list")
	echo "FAIL agent-autonomy：列举 ./pkg/agent 测试失败（编译错误？）"
	printf 'FAIL\tlist-failed\t./pkg/agent\n' >>"$SUMMARY"
elif [[ -z "$AGENT_TESTS" ]]; then
	# 主包无匹配时按任务书允许的方式回退：必要时 go test ./pkg/agent。
	AGENT_FALLBACK=1
	echo "WARN：./pkg/agent 未匹配到 '${AGENT_PATTERN}'，回退执行整个 ./pkg/agent 测试包。"
	echo "      若长期回退，请检查测试命名或更新本脚本 pattern。"
	printf 'FALLBACK\t./pkg/agent\tpattern=%s\n' "$AGENT_PATTERN" >>"$SUMMARY"
	run_case "agent-autonomy-full-fallback" go test ./pkg/agent -count=1 -timeout "$TEST_TIMEOUT"
else
	AGENT_TOTAL="$(printf '%s\n' "$AGENT_TESTS" | wc -l | tr -d ' ')"
	echo "匹配到 ${AGENT_TOTAL} 个测试（节选）："
	printf '%s\n' "$AGENT_TESTS" | head -20 | sed 's/^/  - /'
	if [[ "$AGENT_TOTAL" -gt 20 ]]; then
		echo "  ...（共 ${AGENT_TOTAL} 个）"
	fi
	AGENT_REGEX="$(build_run_regex "$AGENT_TESTS")"
	run_case "agent-autonomy-defer-progress" go test ./pkg/agent -run "$AGENT_REGEX" -count=1 -timeout "$TEST_TIMEOUT" -v
fi

# 额外包：taskstate 存储、task_update defer、session/memory 持久化。
for pkg in $AUTONOMY_PACKAGES; do
	case "$pkg" in
	./pkg/tools/integration)
		run_dynamic_package "tools-integration-defer" "$pkg" 'Defer|Progress|TaskState|Autonomy'
		;;
	*)
		run_dynamic_package "custom-$(printf '%s' "$pkg" | sed 's#^[./]*##; s#[/.]#-#g')" "$pkg" 'TaskState|Defer|Progress|Autonomy'
		;;
	esac
done

# ------------------------------ 汇总 ---------------------------------------
TOTAL_STEPS=$((PASS_COUNT + ${#FAILED_STEPS[@]} + SKIP_COUNT))

{
	echo ""
	echo "==> 总计：${TOTAL_STEPS} 项，通过 ${PASS_COUNT}，失败 ${#FAILED_STEPS[@]}，跳过 ${SKIP_COUNT}"
	echo "agent 回退全包: ${AGENT_FALLBACK}"
} >>"$SUMMARY"

echo ""
if [[ "${#FAILED_STEPS[@]}" -gt 0 ]]; then
	echo "自主轮门禁失败：${#FAILED_STEPS[@]}/${TOTAL_STEPS} 项失败"
	for name in ${FAILED_STEPS[@]+"${FAILED_STEPS[@]}"}; do
		echo "  - ${name}"
	done
	echo "证据目录：$EVIDENCE_DIR"
	exit 1
fi

echo "自主轮/defer/进展判定门禁通过（${PASS_COUNT} 项通过，${SKIP_COUNT} 项跳过，agent 回退=${AGENT_FALLBACK}）"
echo "证据目录：$EVIDENCE_DIR"
exit 0