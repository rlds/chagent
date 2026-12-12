#!/usr/bin/env bash
# =============================================================================
# 非阻断门禁（任务书 §3.6 非阻断纪律 / §11.3 非阻断断言 / T-CROSS-01）
#
# 覆盖内容（全部按测试名动态匹配，名字变化时无需改脚本主体）：
#   1) 主流程非阻断：system 通知/通知队列不阻塞用户入站；
#   2) 维护非阻断：maintenance 调度仅在空闲执行、单飞、不阻塞回合；
#   3) ask / 提问隔离：ask_user_question 与 btw side-question 相关用例
#      （测试名含 Ask/Question 的会一并被动态纳入）；
#   4) 事件总线非阻塞发布、慢通道隔离等主流程旁路用例。
#
# 动态匹配约定：
#   - 先用 `go test <pkg> -list '^Test'` 列出测试，再用 ERE 过滤；
#   - 某包无匹配时输出明确的 SKIP 提示（不静默通过），并在 summary 记录 SKIP；
#   - 列测试失败（编译错误等）按 FAIL 处理。
#
# 设计约束：
#   - set -euo pipefail；失败输出摘要并以非 0 退出；
#   - 临时目录 / 临时 HOME，不污染用户环境；Go 缓存可复用；
#   - 不使用 mock 启动开关，不依赖 server/client/模型等上游服务；
#   - 可在任意 worktree 中执行：仓库根由脚本自身目录推导。
#
# 用法：
#   ./scripts/nonblocking-gate.sh
#
# 可覆盖环境变量：
#   GATE_EVIDENCE_ROOT / GATE_EVIDENCE_DIR / GATE_TEST_TIMEOUT / GATE_KEEP_TMP / GATE_GOCACHE
#   GATE_NONBLOCKING_PACKAGES  追加/覆盖包列表（空格分隔，默认见脚本内 DEFAULT_PACKAGES）
# =============================================================================
set -euo pipefail

# 由脚本自身位置推导仓库根。
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

# ------------------------------ 参数与环境 ---------------------------------
UTC_STAMP="${GATE_UTC_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
EVIDENCE_ROOT="${GATE_EVIDENCE_ROOT:-$ROOT/build/gates}"
EVIDENCE_DIR="${GATE_EVIDENCE_DIR:-$EVIDENCE_ROOT/$UTC_STAMP}/nonblocking-gate"
TEST_TIMEOUT="${GATE_TEST_TIMEOUT:-600s}"

# 默认包列表：主流程（agent/channels/events/commands）中与“非阻断/提问”相关的包。
# 可通过 GATE_NONBLOCKING_PACKAGES 覆盖（空格分隔）。
DEFAULT_PACKAGES="./pkg/agent ./pkg/events ./pkg/channels ./pkg/commands"
PACKAGES="${GATE_NONBLOCKING_PACKAGES:-$DEFAULT_PACKAGES}"

mkdir -p "$EVIDENCE_DIR"

# 临时目录 + 临时 HOME，避免污染用户环境；Go 缓存显式固定以便重复执行。
# 归一化 TMPDIR：去掉尾部斜杠，避免 mktemp 生成含 // 的路径。
# （部分测试断言 workspace 字符串，含 // 的路径会导致假失败。）
BASE_TMP="${TMPDIR:-/tmp}"
while [[ "$BASE_TMP" == */ ]]; do BASE_TMP="${BASE_TMP%/}"; done
GATE_TMP="$(mktemp -d "${BASE_TMP}/chagent-gate-nonblocking.XXXXXX")"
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

# ------------------------------ 通用函数 -----------------------------------

# 失败摘要：关键行 + 末尾 40 行。
print_failure_summary() {
	local log="$1"
	echo "------ 失败摘要（${log}）------"
	grep -nE -- '(--- FAIL|^FAIL|panic:|fatal error|WARNING: DATA RACE|Error Trace|\.go:[0-9]+:)' "$log" | head -40 || true
	echo "------ 日志末尾 40 行 ------"
	tail -n 40 "$log" || true
	echo "------------------------------"
}

# 运行一步 go test；失败记录但不立即退出，最后统一汇总。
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

# 动态列出包内匹配的测试名；返回 2 表示列测试失败（编译错误等）。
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

# 多行测试名 -> ^(A|B|C)$
build_run_regex() {
	local tests="$1"
	local joined=""
	joined="$(printf '%s\n' "$tests" | paste -sd'|' -)"
	printf '^(%s)$' "$joined"
}

# 对一个包做“动态匹配 + 运行/跳过”。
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
		echo "SKIP ${label}：${pkg} 未匹配到 pattern '${pattern}' 的测试。"
		echo "     说明：可能是相关测试尚未合入当前分支，或测试命名已变化；"
		echo "     处理：合入后本脚本会自动纳入；若确认命名变化请更新本脚本 pattern。"
		printf 'SKIP\t%s\tpattern=%s\n' "$label" "$pattern" >>"$SUMMARY"
		return 0
	fi
	# 统计匹配到的测试个数（注意 ${#tests} 是字符串长度，不是行数）。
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
		echo "script: nonblocking-gate.sh"
		echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "repo_root: $ROOT"
		echo "git_branch: $(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
		echo "git_head: $(git rev-parse HEAD 2>/dev/null || echo unknown)"
		echo "go_version: $(go version)"
		echo "goos_goarch: $(go env GOOS)/$(go env GOARCH)"
		echo "test_timeout: $TEST_TIMEOUT"
		echo "packages: $PACKAGES"
	} >"$EVIDENCE_DIR/env.txt"
}

# ------------------------------ 执行 ---------------------------------------
if ! command -v go >/dev/null 2>&1; then
	echo "FAIL：未找到 go 命令，无法运行非阻断门禁" >&2
	printf 'FAIL\tgo-not-found\n' >>"$SUMMARY"
	exit 1
fi

write_env_info

echo "非阻断门禁开始：仓库根=$ROOT"
echo "证据目录：$EVIDENCE_DIR"

# 每个包使用独立的匹配 pattern；命名变化时只需调整这里。
for pkg in $PACKAGES; do
	case "$pkg" in
	./pkg/agent)
		run_dynamic_package "agent-nonblocking-maintenance" "$pkg" 'Notify|Notification|Maintenance|NonBlocking|NonBlock|SystemNotification|Ask|Question'
		;;
	./pkg/events)
		run_dynamic_package "events-nonblocking-publish" "$pkg" 'NonBlocking|NonBlock|BlockBackpressure|Drop'
		;;
	./pkg/channels)
		run_dynamic_package "channels-slow-channel-isolation" "$pkg" 'SlowChannel|DoesNotBlock'
		;;
	./pkg/commands)
		run_dynamic_package "commands-question-command" "$pkg" 'Question|Ask'
		;;
	*)
		run_dynamic_package "custom-$(printf '%s' "$pkg" | tr '/.' '--')" "$pkg" 'Notify|Notification|Maintenance|NonBlocking|NonBlock|Ask|Question'
		;;
	esac
done

# ------------------------------ 汇总 ---------------------------------------
TOTAL_STEPS=$((PASS_COUNT + ${#FAILED_STEPS[@]} + SKIP_COUNT))

{
	echo ""
	echo "==> 总计：${TOTAL_STEPS} 项，通过 ${PASS_COUNT}，失败 ${#FAILED_STEPS[@]}，跳过 ${SKIP_COUNT}"
} >>"$SUMMARY"

echo ""
if [[ "${#FAILED_STEPS[@]}" -gt 0 ]]; then
	echo "非阻断门禁失败：${#FAILED_STEPS[@]}/${TOTAL_STEPS} 项失败"
	for name in ${FAILED_STEPS[@]+"${FAILED_STEPS[@]}"}; do
		echo "  - ${name}"
	done
	echo "证据目录：$EVIDENCE_DIR"
	exit 1
fi

if [[ "$SKIP_COUNT" -gt 0 ]]; then
	echo "非阻断门禁通过（${PASS_COUNT} 项通过，${SKIP_COUNT} 项因本分支暂无匹配测试而跳过；详见上方 SKIP 提示）"
else
	echo "非阻断门禁通过（${PASS_COUNT} 项全部通过）"
fi
echo "证据目录：$EVIDENCE_DIR"
exit 0