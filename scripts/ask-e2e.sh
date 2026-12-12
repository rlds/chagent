#!/usr/bin/env bash
# =============================================================================
# ask_user_question 测试入口（任务书 §9 交互 / §11.3 / §11.5 / T-CROSS-01）
#
# 目标：
#   1) 按测试名动态匹配 Ask / Question / ask_user_question 相关用例并运行；
#   2) 提供“默认关闭 / 显式启用”两态说明与默认关闭态断言
#      （默认关闭时工具集合为 23，chess 运行期 22；ask_user_question 不注册）；
#   3) 明确本脚本不修改配置、不重启 client、不依赖真实上游服务；
#      启用态真实问答链路（answered/timeout/canceled/error）按任务书 §12.5
#      E2E-03~06 执行，配置开关辅助见 scripts/config-toggle-matrix.sh。
#
# 当前分支注意：
#   ask_user_question 的实现/用例可能尚未合入（INTERACT-01 等任务）。
#   本脚本会：
#     - 默认模式：动态匹配到的用例照常运行，并执行默认关闭态工具契约断言；
#     - 启用模式：若仍无 ask 主体用例，输出明确 SKIP 提示（不假绿）；
#     - 设置 ASK_STRICT=1 时，无匹配改为失败，供最终集成门禁使用。
#
# 设计约束：
#   - set -euo pipefail；失败输出摘要并以非 0 退出；
#   - 临时目录 / 临时 HOME；不使用 mock 启动开关；不依赖上游服务；
#   - 可在任意 worktree 中执行：仓库根由脚本自身目录推导。
#
# 用法：
#   ./scripts/ask-e2e.sh                    # 默认关闭态
#   ASK_MODE=enabled ./scripts/ask-e2e.sh   # 启用态（真实链路需另按 §12.2.1 操作）
#   ASK_STRICT=1 ./scripts/ask-e2e.sh       # 无匹配即失败（最终集成门禁）
#
# 可覆盖环境变量：
#   ASK_MODE             default | enabled（默认 default）
#   ASK_STRICT           1 = 无匹配/无实现按 FAIL 处理（默认 0）
#   ASK_PACKAGES         动态匹配的包列表（默认 "./pkg/agent ./pkg/tools ./pkg/config"）
#   GATE_EVIDENCE_ROOT / GATE_EVIDENCE_DIR / GATE_TEST_TIMEOUT / GATE_KEEP_TMP / GATE_GOCACHE
# =============================================================================
set -euo pipefail

# 由脚本自身位置推导仓库根。
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

# ------------------------------ 参数与环境 ---------------------------------
UTC_STAMP="${GATE_UTC_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
EVIDENCE_ROOT="${GATE_EVIDENCE_ROOT:-$ROOT/build/gates}"
EVIDENCE_DIR="${GATE_EVIDENCE_DIR:-$EVIDENCE_ROOT/$UTC_STAMP}/ask-e2e"
TEST_TIMEOUT="${GATE_TEST_TIMEOUT:-600s}"
ASK_MODE="${ASK_MODE:-default}"
ASK_STRICT="${ASK_STRICT:-0}"
DEFAULT_ASK_PACKAGES="./pkg/agent ./pkg/tools ./pkg/config"
ASK_PACKAGES="${ASK_PACKAGES:-$DEFAULT_ASK_PACKAGES}"

# ASK_MODE 只能是 default / enabled，避免拼错后含义不清。
if [[ "$ASK_MODE" != "default" && "$ASK_MODE" != "enabled" ]]; then
	echo "FAIL：ASK_MODE 只能是 default 或 enabled，当前为 '${ASK_MODE}'" >&2
	exit 2
fi

mkdir -p "$EVIDENCE_DIR"

# 临时目录 + 临时 HOME；Go 缓存显式固定以便重复执行。
# 归一化 TMPDIR：去掉尾部斜杠，避免 mktemp 生成含 // 的路径。
BASE_TMP="${TMPDIR:-/tmp}"
while [[ "$BASE_TMP" == */ ]]; do BASE_TMP="${BASE_TMP%/}"; done
GATE_TMP="$(mktemp -d "${BASE_TMP}/chagent-gate-ask-e2e.XXXXXX")"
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
ASK_IMPL_PRESENT=0
ASK_TESTS_FOUND=0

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

write_env_info() {
	{
		echo "script: ask-e2e.sh"
		echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "repo_root: $ROOT"
		echo "git_branch: $(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
		echo "git_head: $(git rev-parse HEAD 2>/dev/null || echo unknown)"
		echo "go_version: $(go version)"
		echo "goos_goarch: $(go env GOOS)/$(go env GOARCH)"
		echo "ask_mode: $ASK_MODE"
		echo "ask_strict: $ASK_STRICT"
		echo "ask_packages: $ASK_PACKAGES"
		echo "test_timeout: $TEST_TIMEOUT"
	} >"$EVIDENCE_DIR/env.txt"
}

# ask 实现是否已存在于非测试 Go 源码（用于区分“仅测试引用了 ask”的情况）。
detect_ask_impl() {
	if grep -rq --include='*.go' 'ask_user_question' pkg 2>/dev/null; then
		# 排除只在测试文件中出现的情况。
		if grep -rl --include='*.go' 'ask_user_question' pkg 2>/dev/null | grep -v '_test\.go' | grep -q .; then
			printf '1'
			return 0
		fi
	fi
	printf '0'
}

# ------------------------------ 执行 ---------------------------------------
if ! command -v go >/dev/null 2>&1; then
	echo "FAIL：未找到 go 命令，无法运行 ask 门禁" >&2
	printf 'FAIL\tgo-not-found\n' >>"$SUMMARY"
	exit 1
fi

write_env_info

echo "ask_user_question 测试入口：仓库根=$ROOT"
echo "模式：${ASK_MODE}；严格模式：${ASK_STRICT}；证据目录：$EVIDENCE_DIR"
echo ""
echo "两态说明："
echo "  [默认关闭] tools.ask_user_question.enabled 缺省/false："
echo "             ask 不注册（默认 23 工具，chess 运行期 22），模型不询问、不阻塞；"
echo "  [显式启用] workspace/config.json 置 tools.ask_user_question.enabled=true："
echo "             重启 client/agent 后 ask 注册（24 工具，chess 23），"
echo "             工具结果为 answered/timeout/canceled/error 四态；"
echo "  配置开关辅助（备份/修改/恢复，不自动重启）：scripts/config-toggle-matrix.sh；"
echo "  启用态真实链路：任务书 §12.2.1 启配置 + 重启 client，再执行 §12.5 E2E-03~06。"
echo "  本脚本不修改 config、不重启 client、不依赖 server/client/模型等上游服务。"

ASK_IMPL_PRESENT="$(detect_ask_impl)"
if [[ "$ASK_IMPL_PRESENT" == "1" ]]; then
	echo ""
	echo "本分支已检测到 ask_user_question 非测试源码。"
else
	echo ""
	echo "提示：本分支尚未检测到 ask_user_question 非测试源码（实现可能未合入）；"
	echo "      启用态用例缺失时本脚本会明确 SKIP，而不是假绿。"
fi
printf 'impl_present: %s\n' "$ASK_IMPL_PRESENT" >>"$SUMMARY"

# 1) 默认关闭态断言：工具契约测试确认默认集合为 23 且不含 ask。
if [[ "$ASK_MODE" == "default" ]]; then
	DEFAULT_TESTS=""
	DEFAULT_LIST_RC=0
	echo ""
	echo "---- 默认关闭态：动态匹配工具契约断言（pattern: DefaultToolContract）"
	DEFAULT_TESTS="$(match_tests ./pkg/agent 'DefaultToolContract')" || DEFAULT_LIST_RC=$?
	if [[ "$DEFAULT_LIST_RC" -eq 2 ]]; then
		FAILED_STEPS+=("default-off-list")
		echo "FAIL default-off：列举 ./pkg/agent 测试失败（编译错误？）"
		printf 'FAIL\tlist-failed\t./pkg/agent\n' >>"$SUMMARY"
	elif [[ -z "$DEFAULT_TESTS" ]]; then
		SKIP_COUNT=$((SKIP_COUNT + 1))
		echo "SKIP default-off：未匹配到 DefaultToolContract 测试（可能命名变化）。"
		printf 'SKIP\tdefault-off\tno-DefaultToolContract\n' >>"$SUMMARY"
	else
		echo "匹配到：$(printf '%s' "$DEFAULT_TESTS" | paste -sd' ' -)"
		DEFAULT_REGEX="$(build_run_regex "$DEFAULT_TESTS")"
		run_case "default-off-tool-contract" go test ./pkg/agent -run "$DEFAULT_REGEX" -count=1 -timeout "$TEST_TIMEOUT" -v
	fi
else
	echo ""
	echo "---- 启用态：跳过默认关闭态工具契约断言（需要先按 §12.2.1 启配置并重启）。"
	printf 'NOTE\tenabled-mode\tskip-default-off-assertion\n' >>"$SUMMARY"
fi

# 2) 动态匹配并运行 Ask/Question/ask_user_question 相关测试。
ASK_PATTERN='Ask|Question|ask_user_question|AskUserQuestion'
for pkg in $ASK_PACKAGES; do
	ASK_TESTS=""
	ASK_LIST_RC=0
	echo ""
	echo "---- 动态匹配：${pkg}（pattern: ${ASK_PATTERN}）"
	ASK_TESTS="$(match_tests "$pkg" "$ASK_PATTERN")" || ASK_LIST_RC=$?
	if [[ "$ASK_LIST_RC" -eq 2 ]]; then
		FAILED_STEPS+=("ask-list-$(printf '%s' "$pkg" | sed 's#^[./]*##; s#[/.]#-#g')")
		echo "FAIL ${pkg}：列举测试失败（编译错误？）"
		printf 'FAIL\tlist-failed\t%s\n' "$pkg" >>"$SUMMARY"
		continue
	fi
	if [[ -z "$ASK_TESTS" ]]; then
		SKIP_COUNT=$((SKIP_COUNT + 1))
		echo "SKIP ${pkg}：未匹配到 pattern '${ASK_PATTERN}' 的测试。"
		echo "     说明：ask_user_question 主体用例可能尚未合入当前分支（INTERACT-01）。"
		printf 'SKIP\t%s\tpattern=%s\n' "$pkg" "$ASK_PATTERN" >>"$SUMMARY"
		continue
	fi
	ASK_TESTS_FOUND=1
	ASK_TOTAL="$(printf '%s\n' "$ASK_TESTS" | wc -l | tr -d ' ')"
	echo "匹配到 ${ASK_TOTAL} 个测试（节选）："
	printf '%s\n' "$ASK_TESTS" | head -20 | sed 's/^/  - /'
	if [[ "$ASK_TOTAL" -gt 20 ]]; then
		echo "  ...（共 ${ASK_TOTAL} 个）"
	fi
	pkg_label="$(printf '%s' "$pkg" | sed 's#^[./]*##; s#[/.]#-#g')"
	ASK_REGEX="$(build_run_regex "$ASK_TESTS")"
	run_case "ask-${pkg_label}" go test "$pkg" -run "$ASK_REGEX" -count=1 -timeout "$TEST_TIMEOUT" -v
done

# 3) 启用态且无 ask 主体用例：给出明确 SKIP（严格模式失败）。
if [[ "$ASK_MODE" == "enabled" && "$ASK_TESTS_FOUND" -eq 0 ]]; then
	echo ""
	if [[ "$ASK_STRICT" == "1" ]]; then
		echo "FAIL：ASK_MODE=enabled 但未匹配到任何 ask 相关测试；ASK_STRICT=1 要求必须有 ask 用例。"
		FAILED_STEPS+=("enabled-no-ask-tests")
		printf 'FAIL\tenabled-no-ask-tests\n' >>"$SUMMARY"
	else
		SKIP_COUNT=$((SKIP_COUNT + 1))
		echo "SKIP：ASK_MODE=enabled 但当前分支未匹配到 ask 主体测试。"
		echo "      待 INTERACT-01 合入后本脚本会自动纳入；最终集成门禁建议加 ASK_STRICT=1。"
		printf 'SKIP\tenabled-no-ask-tests\t(default; strict=%s)\n' "$ASK_STRICT" >>"$SUMMARY"
	fi
fi

# 4) 严格模式：无 ask 实现/无用例均失败（供最终集成门禁使用）。
if [[ "$ASK_STRICT" == "1" && "$ASK_IMPL_PRESENT" != "1" ]]; then
	echo ""
	echo "FAIL：ASK_STRICT=1 但未检测到 ask_user_question 实现（非测试源码）。"
	FAILED_STEPS+=("strict-no-ask-impl")
	printf 'FAIL\tstrict-no-ask-impl\n' >>"$SUMMARY"
fi

# ------------------------------ 汇总 ---------------------------------------
TOTAL_STEPS=$((PASS_COUNT + ${#FAILED_STEPS[@]} + SKIP_COUNT))

{
	echo ""
	echo "==> 总计：${TOTAL_STEPS} 项，通过 ${PASS_COUNT}，失败 ${#FAILED_STEPS[@]}，跳过 ${SKIP_COUNT}"
	echo "impl_present: ${ASK_IMPL_PRESENT}"
	echo "ask_tests_found: ${ASK_TESTS_FOUND}"
} >>"$SUMMARY"

echo ""
if [[ "${#FAILED_STEPS[@]}" -gt 0 ]]; then
	echo "ask 门禁失败：${#FAILED_STEPS[@]}/${TOTAL_STEPS} 项失败"
	for name in ${FAILED_STEPS[@]+"${FAILED_STEPS[@]}"}; do
		echo "  - ${name}"
	done
	echo "证据目录：$EVIDENCE_DIR"
	exit 1
fi

echo "ask 门禁通过（${PASS_COUNT} 项通过，${SKIP_COUNT} 项跳过；impl_present=${ASK_IMPL_PRESENT}，ask_tests_found=${ASK_TESTS_FOUND}）"
echo "证据目录：$EVIDENCE_DIR"
exit 0