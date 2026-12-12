#!/usr/bin/env bash
# =============================================================================
# 并发压测门禁（任务书 §10 T-CONC-06 / §11.1 竞态压测 / T-CROSS-01）
#
# 覆盖内容：
#   - 对 agent / tools / memory / session / memorywrite / tools/fs 分批执行
#     `go test -race`，默认重复 3 次（STRESS_RUNS 覆盖）；
#   - 汇总“数据竞争数 / 失败批次数”，全部为 0 才通过；
#   - 覆盖 20 会话并行写、双进程记忆写、reload/注册表并发、并行工具批等
#     T-CONC 场景对应的既有测试（详见各包测试）。
#
# 设计约束：
#   - set -euo pipefail；失败输出摘要并以非 0 退出；
#   - 临时目录 / 临时 HOME，不污染用户环境；Go 缓存可复用；
#   - 不依赖 server/client/模型等上游服务，也不使用 mock 启动开关；
#   - 可在任意 worktree 中执行：仓库根由脚本自身目录推导。
#
# 用法：
#   ./scripts/concurrency-stress.sh
#   STRESS_RUNS=5 ./scripts/concurrency-stress.sh
#   STRESS_PACKAGES="./pkg/memorywrite ./pkg/tools/fs" STRESS_RUNS=1 ./scripts/concurrency-stress.sh
#
# 可覆盖环境变量：
#   STRESS_RUNS          重复次数（默认 3，必须为正整数）
#   STRESS_PACKAGES      包列表（空格分隔，默认见下方 DEFAULT_STRESS_PACKAGES）
#   STRESS_FAIL_FAST=1   首个失败/竞争出现后立即停止后续批次
#   GATE_EVIDENCE_ROOT   证据根目录（默认 <repo>/build/gates）
#   GATE_EVIDENCE_DIR    直接指定证据目录（默认 $GATE_EVIDENCE_ROOT/<UTC>）
#   GATE_TEST_TIMEOUT    go test 超时（默认 900s；-race 较慢）
#   GATE_KEEP_TMP=1      保留临时目录
#   GATE_GOCACHE         Go 构建缓存目录（默认沿用当前 GOCACHE）
#
# 证据（默认写入 build/gates/<UTC>/）：
#   env.txt              环境与参数（git HEAD、go version、平台、STRESS_RUNS 等）
#   run-<n>-<pkg>.log    每个批次的完整 go test -race 输出
#   summary.txt          汇总：总批次 / 失败批次 / 数据竞争数 / 失败用例名
# =============================================================================
set -euo pipefail

# 由脚本自身位置推导仓库根。
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"
cd "$ROOT"

# ------------------------------ 参数与环境 ---------------------------------
UTC_STAMP="${GATE_UTC_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
EVIDENCE_ROOT="${GATE_EVIDENCE_ROOT:-$ROOT/build/gates}"
# 按任务书要求：并发压测证据直接落在 build/gates/<UTC>/ 下。
EVIDENCE_DIR="${GATE_EVIDENCE_DIR:-$EVIDENCE_ROOT/$UTC_STAMP}"
TEST_TIMEOUT="${GATE_TEST_TIMEOUT:-900s}"
STRESS_RUNS="${STRESS_RUNS:-3}"
STRESS_FAIL_FAST="${STRESS_FAIL_FAST:-0}"

DEFAULT_STRESS_PACKAGES="./pkg/agent ./pkg/tools ./pkg/memory ./pkg/session ./pkg/memorywrite ./pkg/tools/fs"
STRESS_PACKAGES="${STRESS_PACKAGES:-$DEFAULT_STRESS_PACKAGES}"

# 参数校验：避免 STRESS_RUNS 写成非数字导致循环异常。
if ! [[ "$STRESS_RUNS" =~ ^[1-9][0-9]*$ ]]; then
	echo "FAIL：STRESS_RUNS 必须为正整数，当前为 '${STRESS_RUNS}'" >&2
	exit 2
fi
if [[ -z "${STRESS_PACKAGES// /}" ]]; then
	echo "FAIL：STRESS_PACKAGES 不能为空" >&2
	exit 2
fi

mkdir -p "$EVIDENCE_DIR"
SUMMARY="$EVIDENCE_DIR/summary.txt"
: >"$SUMMARY"

# 临时目录 + 临时 HOME；Go 缓存显式固定以便重复执行。
# 归一化 TMPDIR：去掉尾部斜杠，避免 mktemp 生成含 // 的路径。
# （部分测试断言 workspace 字符串，含 // 的路径会导致假失败。）
BASE_TMP="${TMPDIR:-/tmp}"
while [[ "$BASE_TMP" == */ ]]; do BASE_TMP="${BASE_TMP%/}"; done
GATE_TMP="$(mktemp -d "${BASE_TMP}/chagent-gate-concurrency.XXXXXX")"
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

# ------------------------------ 通用函数 -----------------------------------

# 失败摘要：关键行 + 末尾 40 行（-race 日志可能很长）。
print_failure_summary() {
	local log="$1"
	echo "------ 失败摘要（${log}）------"
	grep -nE -- '(--- FAIL|^FAIL|panic:|fatal error|WARNING: DATA RACE|race detected|Error Trace|\.go:[0-9]+:)' "$log" | head -60 || true
	echo "------ 日志末尾 40 行 ------"
	tail -n 40 "$log" || true
	echo "------------------------------"
}

# 包路径 -> 安全文件名片段，例如 ./pkg/tools/fs -> pkg-tools-fs
sanitize_pkg_name() {
	printf '%s' "$1" | sed 's#^[./]*##; s#[/.]#-#g'
}

# 从日志里统计 DATA RACE 标记数。
count_race_markers() {
	local log="$1"
	local n=0
	n="$(grep -c 'WARNING: DATA RACE' "$log" 2>/dev/null || true)"
	[[ -z "$n" ]] && n=0
	printf '%s' "$n"
}

# 从日志里提取失败用例名（用于 summary/handoff）。
extract_failed_tests() {
	local log="$1"
	grep -E -- '^--- FAIL: [A-Za-z0-9_]+' "$log" 2>/dev/null | sed -E 's/^--- FAIL: ([A-Za-z0-9_]+).*/\1/' | sort -u || true
}

write_env_info() {
	{
		echo "script: concurrency-stress.sh"
		echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "repo_root: $ROOT"
		echo "git_branch: $(git rev-parse --abbrev-ref HEAD 2>/dev/null || echo unknown)"
		echo "git_head: $(git rev-parse HEAD 2>/dev/null || echo unknown)"
		echo "go_version: $(go version)"
		echo "goos_goarch: $(go env GOOS)/$(go env GOARCH)"
		echo "stress_runs: $STRESS_RUNS"
		echo "stress_packages: $STRESS_PACKAGES"
		echo "test_timeout: $TEST_TIMEOUT"
		echo "stress_fail_fast: $STRESS_FAIL_FAST"
		echo "cgo_enabled: $(go env CGO_ENABLED)"
	} >"$EVIDENCE_DIR/env.txt"
}

# ------------------------------ 执行 ---------------------------------------
if ! command -v go >/dev/null 2>&1; then
	echo "FAIL：未找到 go 命令，无法运行并发压测门禁" >&2
	printf 'FAIL\tgo-not-found\n' >>"$SUMMARY"
	exit 1
fi

write_env_info

echo "并发压测门禁开始：仓库根=$ROOT"
echo "重复次数：${STRESS_RUNS}；包：${STRESS_PACKAGES}"
echo "证据目录：$EVIDENCE_DIR"

FAILED_BATCHES=()
FAILED_TESTS=()
RACE_TOTAL=0
TOTAL_BATCHES=0
BATCH_RESULTS="$EVIDENCE_DIR/batches.txt"
: >"$BATCH_RESULTS"

stop_early=0
for run in $(seq 1 "$STRESS_RUNS"); do
	if [[ "$stop_early" -eq 1 ]]; then
		break
	fi
	for pkg in $STRESS_PACKAGES; do
		if [[ "$stop_early" -eq 1 ]]; then
			break
		fi
		TOTAL_BATCHES=$((TOTAL_BATCHES + 1))
		safe="$(sanitize_pkg_name "$pkg")"
		log="$EVIDENCE_DIR/run-${run}-${safe}.log"
		echo ""
		echo "==> [run ${run}/${STRESS_RUNS}] go test -race ${pkg}"
		rc=0
		go test -race -count=1 -timeout "$TEST_TIMEOUT" "$pkg" >"$log" 2>&1 || rc=$?
		races="$(count_race_markers "$log")"
		RACE_TOTAL=$((RACE_TOTAL + races))
		if [[ "$rc" -eq 0 && "$races" -eq 0 ]]; then
			echo "PASS run=${run} ${pkg}（race=0）"
			printf 'PASS\trun=%d\tpkg=%s\trace=0\n' "$run" "$pkg" >>"$BATCH_RESULTS"
		else
			FAILED_BATCHES+=("run=${run} pkg=${pkg}")
			echo "FAIL run=${run} ${pkg}（exit=${rc}，race=${races}，日志：${log}）"
			print_failure_summary "$log"
			{
				printf 'FAIL\trun=%d\tpkg=%s\texit=%d\trace=%d\n' "$run" "$pkg" "$rc" "$races"
			} >>"$BATCH_RESULTS"
			# 收集失败用例名，便于 handoff 与责任定位。
			failed_names="$(extract_failed_tests "$log")"
			if [[ -n "$failed_names" ]]; then
				while IFS= read -r tname; do
					[[ -z "$tname" ]] && continue
					FAILED_TESTS+=("${pkg}::${tname}")
				done <<<"$failed_names"
			fi
			if [[ "$STRESS_FAIL_FAST" == "1" ]]; then
				echo "提示：STRESS_FAIL_FAST=1，提前停止后续批次。"
				stop_early=1
			fi
		fi
	done
done

# ------------------------------ 汇总 ---------------------------------------
{
	echo ""
	echo "==> 并发压测汇总"
	echo "总批次数: ${TOTAL_BATCHES}"
	echo "失败批次: ${#FAILED_BATCHES[@]}"
	echo "数据竞争: ${RACE_TOTAL}"
	echo "重复次数: ${STRESS_RUNS}"
	if [[ "${#FAILED_TESTS[@]}" -gt 0 ]]; then
		echo "失败用例:"
		printf '  - %s\n' ${FAILED_TESTS[@]+"${FAILED_TESTS[@]}"}
	fi
} >>"$SUMMARY"

echo ""
if [[ "${#FAILED_BATCHES[@]}" -gt 0 || "$RACE_TOTAL" -gt 0 ]]; then
	echo "并发压测门禁失败：失败批次 ${#FAILED_BATCHES[@]}/${TOTAL_BATCHES}，数据竞争 ${RACE_TOTAL}"
	for b in ${FAILED_BATCHES[@]+"${FAILED_BATCHES[@]}"}; do
		echo "  - ${b}"
	done
	if [[ "${#FAILED_TESTS[@]}" -gt 0 ]]; then
		echo "失败用例："
		printf '  - %s\n' ${FAILED_TESTS[@]+"${FAILED_TESTS[@]}"}
	fi
	echo "证据目录：$EVIDENCE_DIR"
	exit 1
fi

echo "并发压测门禁通过：${TOTAL_BATCHES} 个批次全部通过，0 数据竞争 / 0 失败（重复 ${STRESS_RUNS} 次）"
echo "证据目录：$EVIDENCE_DIR"
exit 0