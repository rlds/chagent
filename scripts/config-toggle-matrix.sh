#!/usr/bin/env bash
# =============================================================================
# 配置开关矩阵辅助脚本（任务书 §11.5 CFG-01~09 / §12.5 E2E-11 / T-CROSS-01）
#
# 职责（只做安全校验、备份、修改、恢复与提示，不自动重启 client）：
#   1) list    打印 CFG-01~09 矩阵（配置项、取值、期望行为）；
#   2) show    给定测试 agent 的 workspace/config.json，只读展示相关配置项现值；
#   3) apply   备份 config.json，按用例修改目标配置项，打印“重启生效”与恢复命令；
#   4) restore 用备份恢复 config.json（单用例或恢复到最早基线 all）。
#
# 安全边界（与任务书 §11.5 一致）：
#   - 只允许修改白名单内的配置项（version 永不被改动）；
#   - 修改前强制备份并字节级校验备份；写入采用“临时文件 + 原子 rename”；
#   - 拒绝修改仓库 git 跟踪的 config 文件；
#   - 不修改 client/server/web/mole 代码或配置格式，不自动重启 client，不依赖上游服务；
#   - 配置默认 gateway.hot_reload=false：脚本只提示需要重启才生效，不替你重启；
#   - 证据只记录目标配置项片段（不含 api_key 等敏感信息），写入 build/gates/<UTC>/。
#
# 用法：
#   ./scripts/config-toggle-matrix.sh list
#   ./scripts/config-toggle-matrix.sh show    --config <workspace/config.json>
#   ./scripts/config-toggle-matrix.sh apply   --config <workspace/config.json> --case CFG-02 [--value true] [--dry-run]
#   ./scripts/config-toggle-matrix.sh restore --config <workspace/config.json> --case CFG-02
#   ./scripts/config-toggle-matrix.sh restore --config <workspace/config.json> --case all
#
# 可覆盖环境变量：
#   GATE_EVIDENCE_ROOT  证据根目录（默认 <repo>/build/gates）
#   GATE_EVIDENCE_DIR   直接指定证据目录（默认 $GATE_EVIDENCE_ROOT/<UTC>）
#
# 注意：本脚本不执行任何重启；apply 后会打印任务书 §12.3 的重启要点，需人工确认后执行。
# =============================================================================
set -euo pipefail

# 由脚本自身位置推导仓库根（用于拦截“误改仓库内配置”与证据目录）。
SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

UTC_STAMP="${GATE_UTC_STAMP:-$(date -u +%Y%m%dT%H%M%SZ)}"
EVIDENCE_ROOT="${GATE_EVIDENCE_ROOT:-$ROOT/build/gates}"
EVIDENCE_BASE="${GATE_EVIDENCE_DIR:-$EVIDENCE_ROOT/$UTC_STAMP}/config-toggle-matrix"

CONFIG=""
CASE_ID=""
VALUE=""
DRY_RUN=0
CMD=""

# ------------------------------ 基础函数 -----------------------------------
die() {
	echo "错误：$*" >&2
	exit 1
}

usage() {
	cat <<'EOF'
配置开关矩阵辅助脚本（CFG-01~09）

用法：
  scripts/config-toggle-matrix.sh list
  scripts/config-toggle-matrix.sh show    --config <workspace/config.json>
  scripts/config-toggle-matrix.sh apply   --config <workspace/config.json> --case <CFG-01..09> [--value <值>] [--dry-run]
  scripts/config-toggle-matrix.sh restore --config <workspace/config.json> --case <CFG-01..09|all>

说明：
  - apply 自动备份为 <config>.bak.<case-id>，按用例修改目标配置项；
  - 修改后需要重启 client/agent 才生效（本脚本不会自动重启，只打印提示）；
  - restore --case all 恢复为最早的备份基线（测试前状态）；
  - 证据目录：build/gates/<UTC>/config-toggle-matrix/<case-id>/。

CFG 矩阵：
  CFG-01 tools.ask_user_question.enabled = false（缺省/关闭：ask 不注册、不阻塞）
  CFG-02 tools.ask_user_question.enabled = true （启用：ask 注册）
  CFG-03 tools.ask_user_question.enabled = false（从启用改回关闭，验证 pending 清理）
  CFG-04 memory.maintenance.enabled       = false|true（维护开关）
  CFG-05 tools.result_limits.max_tokens   = 小值（如 200，验证截断/spill）
  CFG-06 tools.read_file.mode             = lines|bytes
  CFG-07 memory.inject_max_tokens         = 小值（验证注入预算与“已省略”提示）
  CFG-08 旧工具键（tools.spawn/job_run/message 等）→ 启动成功 + WARN
  CFG-09 未知字段/错误类型 → 未知键忽略；类型错误按配置校验失败（需立即恢复）
EOF
}

# 用例 -> 目标配置项（CFG-08/09 为特殊探针，用说明文字表示）。
case_key() {
	case "$1" in
	CFG-01 | CFG-02 | CFG-03) echo "tools.ask_user_question.enabled" ;;
	CFG-04) echo "memory.maintenance.enabled" ;;
	CFG-05) echo "tools.result_limits.max_tokens" ;;
	CFG-06) echo "tools.read_file.mode" ;;
	CFG-07) echo "memory.inject_max_tokens" ;;
	CFG-08) echo "(旧工具键：tools.spawn / tools.job_run / tools.message)" ;;
	CFG-09) echo "(未知字段 / 错误类型探针)" ;;
	*) echo "" ;;
	esac
}

# 用例 -> 缺省取值。
case_default_value() {
	case "$1" in
	CFG-01 | CFG-03 | CFG-04) echo "false" ;;
	CFG-02) echo "true" ;;
	CFG-05) echo "200" ;;
	CFG-06) echo "lines" ;;
	CFG-07) echo "256" ;;
	CFG-08) echo "spawn,job_run,message" ;;
	CFG-09) echo "unknown" ;;
	*) echo "" ;;
	esac
}

# 用例 -> 期望行为。
case_desc() {
	case "$1" in
	CFG-01) echo "缺省/false：ask_user_question 不注册（默认 23 工具/chess 22），模型不询问、不阻塞" ;;
	CFG-02) echo "true：重启后 ask 注册（24 工具/chess 23），有效 session 可提问、可回答" ;;
	CFG-03) echo "从 true 改回 false 并重启：ask 消失；pending 被清理，无阻塞残留" ;;
	CFG-04) echo "false：无 capture/consolidate 触发；true：仅在空闲触发且不阻塞用户回合" ;;
	CFG-05) echo "小值：工具结果被截断并包含 spill 定位符；恢复默认后行为还原" ;;
	CFG-06) echo "lines/bytes：read_file 输出形状与配置一致" ;;
	CFG-07) echo "小值：记忆注入受预算约束并出现“已省略”提示" ;;
	CFG-08) echo "写入旧工具键：启动成功 + 旧键 WARN（不报错；旧键被安全忽略）" ;;
	CFG-09) echo "unknown：未知键被忽略、启动成功；type：类型错误按配置校验失败（测试后需立即恢复）" ;;
	*) echo "" ;;
	esac
}

# 用例 -> 修改值类型（bool/int/string/special）。
case_value_kind() {
	case "$1" in
	CFG-01 | CFG-02 | CFG-03 | CFG-04) echo "bool" ;;
	CFG-05 | CFG-07) echo "int" ;;
	CFG-06) echo "string" ;;
	*) echo "special" ;;
	esac
}

is_known_case() {
	case "$1" in
	CFG-01 | CFG-02 | CFG-03 | CFG-04 | CFG-05 | CFG-06 | CFG-07 | CFG-08 | CFG-09) return 0 ;;
	*) return 1 ;;
	esac
}

require_python() {
	command -v python3 >/dev/null 2>&1 || die "需要 python3 来安全读写 JSON 配置"
}

# 打印某个配置路径的现值（缺失显示“(缺省)”）。
config_get() {
	local path="$1"
	python3 - "$CONFIG" "$path" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1], encoding="utf-8"))
cur = cfg
for part in sys.argv[2].split("."):
    if not isinstance(cur, dict) or part not in cur:
        print("(缺省)")
        sys.exit(0)
    cur = cur[part]
print(json.dumps(cur, ensure_ascii=False))
PY
}

# 校验 config 为合法 JSON 对象，并打印 version（不修改）。
# 失败时只输出友好错误，不向用户刷 Python traceback。
validate_config() {
	[[ -e "$CONFIG" ]] || die "config 文件不存在：${CONFIG}"
	[[ -f "$CONFIG" ]] || die "config 不是普通文件：${CONFIG}"
	[[ -r "$CONFIG" ]] || die "config 不可读：${CONFIG}"
	local out=""
	if ! out="$(python3 - "$CONFIG" 2>&1 <<'PY'
import json, sys
try:
    cfg = json.load(open(sys.argv[1], encoding="utf-8"))
except Exception as exc:  # noqa: BLE001 - 需要把原因反馈给脚本用户
    print("JSON 解析失败：%s" % (exc,))
    sys.exit(1)
if not isinstance(cfg, dict):
    print("config root 必须是 JSON object")
    sys.exit(1)
print("config version:", cfg.get("version", "(缺省)"))
PY
	)"; then
		echo "config 校验失败：${out}" >&2
		die "config 不是合法 JSON 对象（请先修复，脚本拒绝继续）"
	fi
	echo "$out"
}

# 拒绝修改仓库 git 跟踪的 config 文件，避免把测试配置提交进仓库。
reject_tracked_config() {
	if command -v git >/dev/null 2>&1; then
		if git -C "$ROOT" ls-files --error-unmatch -- "$CONFIG" >/dev/null 2>&1; then
			die "拒绝修改 git 跟踪的文件：${CONFIG}（测试配置不得提交到仓库）"
		fi
	fi
}

# 规范化为绝对路径（config 所在目录必须存在）。
normalize_config_path() {
	[[ -n "$CONFIG" ]] || die "缺少 --config <workspace/config.json>"
	local dir
	dir="$(cd "$(dirname "$CONFIG")" 2>/dev/null && pwd)" || die "config 目录不存在：$(dirname "$CONFIG")"
	CONFIG="$dir/$(basename "$CONFIG")"
}

# 记录证据：before/after/meta 只包含目标配置项片段，不含 api_key 等敏感信息。
write_case_evidence() {
	local case_id="$1"
	local phase="$2"
	local dir="$EVIDENCE_BASE/$case_id"
	mkdir -p "$dir"
	local key
	key="$(case_key "$case_id")"
	{
		echo "case: $case_id"
		echo "phase: $phase"
		echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "config: $CONFIG"
		echo "target: $key"
		echo "value: ${VALUE:-$(case_default_value "$case_id")}"
		echo "expected: $(case_desc "$case_id")"
		echo "git_head: $(git -C "$ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"
	} >"$dir/meta-${phase}.txt"

	case "$case_id" in
	CFG-08)
		python3 - "$CONFIG" "$dir/present-${phase}.txt" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1], encoding="utf-8"))
tools = cfg.get("tools", {}) if isinstance(cfg.get("tools"), dict) else {}
keys = ["spawn", "job_run", "job_list", "job_output", "job_kill", "message", "delegate",
        "spawn_status", "todo", "todo_write", "list_dir", "create_goal", "get_goal",
        "update_goal", "tool_search_tool_bm25", "tool_search_tool_regex"]
present = {k: tools.get(k) for k in keys if k in tools}
open(sys.argv[2], "w", encoding="utf-8").write(json.dumps(present, ensure_ascii=False, indent=2) + "\n")
PY
		;;
	CFG-09)
		python3 - "$CONFIG" "$dir/probe-${phase}.json" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1], encoding="utf-8"))
tools = cfg.get("tools", {}) if isinstance(cfg.get("tools"), dict) else {}
probe = {
    "unknown_field_gate_probe": tools.get("unknown_field_gate_probe"),
    "ask_user_question": tools.get("ask_user_question"),
}
open(sys.argv[2], "w", encoding="utf-8").write(json.dumps(probe, ensure_ascii=False, indent=2) + "\n")
PY
		;;
	*)
		config_get "$key" >"$dir/value-${phase}.txt"
		;;
	esac
}

# ------------------------------ 子命令实现 ---------------------------------

cmd_list() {
	echo "CFG 配置开关矩阵（§11.5）："
	echo ""
	for c in CFG-01 CFG-02 CFG-03 CFG-04 CFG-05 CFG-06 CFG-07 CFG-08 CFG-09; do
		echo "  ${c}"
		echo "    配置项 : $(case_key "$c")"
		echo "    取值   : $(case_default_value "$c")（可用 --value 覆盖）"
		echo "    期望   : $(case_desc "$c")"
		echo ""
	done
	echo "流程：apply（备份+修改）→ 按 §12.3 重启 client/agent 生效 → 验证行为 → restore 恢复。"
	echo "本脚本不会自动重启 client，也不会修改配置格式或上游代码。"
}

cmd_show() {
	require_python
	normalize_config_path
	validate_config
	echo ""
	echo "config：$CONFIG"
	echo ""
	for c in CFG-01 CFG-02 CFG-03 CFG-04 CFG-05 CFG-06 CFG-07; do
		echo "  ${c}  $(case_key "$c") = $(config_get "$(case_key "$c")")"
	done
	echo "  CFG-08 旧工具键现值（仅存在的）："
	python3 - "$CONFIG" <<'PY'
import json, sys
cfg = json.load(open(sys.argv[1], encoding="utf-8"))
tools = cfg.get("tools", {}) if isinstance(cfg.get("tools"), dict) else {}
keys = ["spawn", "job_run", "message", "todo", "list_dir", "create_goal", "get_goal", "update_goal"]
found = {k: tools.get(k) for k in keys if k in tools}
print("    " + (json.dumps(found, ensure_ascii=False) if found else "(无旧工具键)"))
PY
	echo ""
	echo "未恢复的备份文件："
	local found_backup=0
	for b in "$CONFIG".bak.*; do
		[[ -e "$b" ]] || continue
		found_backup=1
		echo "  - $b"
	done
	[[ "$found_backup" -eq 0 ]] && echo "  (无)"
}

# 用 python 修改目标配置项。value_kind: bool/int/string。
mutate_simple_key() {
	local key="$1"
	local raw="$2"
	local kind="$3"
	local tmp
	tmp="$(mktemp "${CONFIG}.gate-tmp.XXXXXX")"
	python3 - "$CONFIG" "$tmp" "$key" "$raw" "$kind" <<'PY'
import json, sys
src, dst, key, raw, kind = sys.argv[1:6]
cfg = json.load(open(src, encoding="utf-8"))
if not isinstance(cfg, dict):
    raise SystemExit("config root must be object")
cur = cfg
parts = key.split(".")
for part in parts[:-1]:
    nxt = cur.get(part)
    if not isinstance(nxt, dict):
        nxt = {}
        cur[part] = nxt
    cur = nxt
if kind == "bool":
    cur[parts[-1]] = raw == "true"
elif kind == "int":
    cur[parts[-1]] = int(raw)
else:
    cur[parts[-1]] = raw
json.dump(cfg, open(dst, "w", encoding="utf-8"), ensure_ascii=False, indent=2)
open(dst, "a", encoding="utf-8").write("\n")
PY
	# 原子替换：同目录 rename，避免半写配置。
	mv -f "$tmp" "$CONFIG"
}

# CFG-08：写入旧工具键（安全忽略，用来验证 WARN）。
mutate_legacy_tool_keys() {
	local tmp
	tmp="$(mktemp "${CONFIG}.gate-tmp.XXXXXX")"
	python3 - "$CONFIG" "$tmp" <<'PY'
import json, sys
src, dst = sys.argv[1:3]
cfg = json.load(open(src, encoding="utf-8"))
tools = cfg.get("tools")
if not isinstance(tools, dict):
    tools = {}
    cfg["tools"] = tools
# 仅补齐缺失的旧键，不覆盖已有配置。
for key in ("spawn", "job_run", "message"):
    if key not in tools:
        tools[key] = {"enabled": False}
json.dump(cfg, open(dst, "w", encoding="utf-8"), ensure_ascii=False, indent=2)
open(dst, "a", encoding="utf-8").write("\n")
PY
	mv -f "$tmp" "$CONFIG"
}

# CFG-09：unknown=未知字段；type=错误类型（预期配置校验失败）。
mutate_cfg09_probe() {
	local mode="$1"
	local tmp
	[[ "$mode" == "unknown" || "$mode" == "type" ]] || die "CFG-09 的 --value 只能是 unknown 或 type"
	tmp="$(mktemp "${CONFIG}.gate-tmp.XXXXXX")"
	python3 - "$CONFIG" "$tmp" "$mode" <<'PY'
import json, sys
src, dst, mode = sys.argv[1:4]
cfg = json.load(open(src, encoding="utf-8"))
tools = cfg.get("tools")
if not isinstance(tools, dict):
    tools = {}
    cfg["tools"] = tools
if mode == "unknown":
    tools["unknown_field_gate_probe"] = True
else:
    ask = tools.get("ask_user_question")
    if not isinstance(ask, dict):
        ask = {}
        tools["ask_user_question"] = ask
    ask["enabled"] = "yes"  # 故意写错类型，预期配置校验失败
json.dump(cfg, open(dst, "w", encoding="utf-8"), ensure_ascii=False, indent=2)
open(dst, "a", encoding="utf-8").write("\n")
PY
	mv -f "$tmp" "$CONFIG"
}

print_restart_hint() {
	local case_id="$1"
	echo ""
	echo "=================================================================="
	echo "下一步：需要重启 client/agent 才能让配置生效（本脚本不会自动重启）。"
	echo "  原因：配置默认 gateway.hot_reload=false，修改 config.json 不会自动生效。"
	echo "  要点（任务书 §12.3，需人工在 build 目录执行并确认无旧 agent 残留）："
	echo "    1) 优雅停止 client：pkill -TERM -f '^\\./client$'，等待其退出（最多约 20s）；"
	echo "    2) 确认旧 agent 已退出：pgrep -af 'build/bin/chagent'（有残留先停掉，避免被收养）；"
	echo "    3) 重新启动 client：nohup ./client > client.log 2>&1 &；"
	echo "    4) 等待 agent 自动恢复启动，校验 /health /ready 与工具清单。"
	echo ""
	echo "  验证后恢复配置（恢复同样需要重启才生效）："
	echo "    $0 restore --config \"$CONFIG\" --case $case_id"
	echo "=================================================================="
}

cmd_apply() {
	require_python
	is_known_case "$CASE_ID" || die "未知用例 '$CASE_ID'（可选 CFG-01..CFG-09）"
	normalize_config_path
	reject_tracked_config
	validate_config

	# 默认值 + 覆盖值 + 类型校验。
	if [[ -z "$VALUE" ]]; then
		VALUE="$(case_default_value "$CASE_ID")"
	fi
	local kind
	kind="$(case_value_kind "$CASE_ID")"
	case "$kind" in
	bool)
		[[ "$VALUE" == "true" || "$VALUE" == "false" ]] || die "${CASE_ID} 取值必须是 true 或 false，当前为 '${VALUE}'"
		;;
	int)
		[[ "$VALUE" =~ ^[1-9][0-9]*$ ]] || die "${CASE_ID} 取值必须是正整数，当前为 '${VALUE}'"
		;;
	string)
		if [[ "$CASE_ID" == "CFG-06" ]]; then
			[[ "$VALUE" == "lines" || "$VALUE" == "bytes" ]] || die "CFG-06 取值必须是 lines 或 bytes，当前为 '${VALUE}'"
		fi
		;;
	special)
		if [[ "$CASE_ID" == "CFG-09" ]]; then
			[[ "$VALUE" == "unknown" || "$VALUE" == "type" ]] || die "CFG-09 取值必须是 unknown 或 type，当前为 '${VALUE}'"
		fi
		;;
	esac

	local backup="$CONFIG.bak.$CASE_ID"
	[[ -e "$backup" ]] && die "已存在未恢复的备份：${backup}；请先执行 restore --case ${CASE_ID}"

	echo "准备应用用例 ${CASE_ID}"
	echo "  config : $CONFIG"
	echo "  目标项 : $(case_key "$CASE_ID")"
	echo "  新值   : $VALUE"
	echo "  期望   : $(case_desc "$CASE_ID")"

	if [[ "$DRY_RUN" == "1" ]]; then
		echo ""
		echo "（--dry-run）未做任何修改、未创建备份。"
		exit 0
	fi

	# 1) 备份并字节校验。
	cp -p "$CONFIG" "$backup"
	if ! cmp -s "$CONFIG" "$backup"; then
		rm -f "$backup"
		die "备份校验失败（备份与源文件不一致），已删除备份并停止"
	fi
	echo "已备份：$backup"

	# 2) 记录 before 证据（只记录目标项片段）。
	write_case_evidence "$CASE_ID" "before"

	# 3) 按用例修改配置。
	case "$CASE_ID" in
	CFG-08) mutate_legacy_tool_keys ;;
	CFG-09) mutate_cfg09_probe "$VALUE" ;;
	*) mutate_simple_key "$(case_key "$CASE_ID")" "$VALUE" "$kind" ;;
	esac

	# 4) 修改后仍是合法 JSON；否则从备份恢复并失败。
	if ! python3 -m json.tool "$CONFIG" >/dev/null 2>&1; then
		cp -p "$backup" "$CONFIG"
		rm -f "$backup"
		die "修改后 config 不是合法 JSON，已从备份恢复；请检查脚本逻辑"
	fi

	# 5) 记录 after 证据。
	write_case_evidence "$CASE_ID" "after"

	{
		echo ""
		echo "结果：${CASE_ID} 已应用（待重启生效）"
		echo "  证据：$EVIDENCE_BASE/$CASE_ID"
		echo "  备份：$backup"
	} | tee -a "$EVIDENCE_BASE/$CASE_ID/apply-output.txt"

	print_restart_hint "$CASE_ID"
	if [[ "$CASE_ID" == "CFG-09" && "$VALUE" == "type" ]]; then
		echo ""
		echo "注意：CFG-09(type) 故意制造类型错误，预期启动/配置校验失败；"
		echo "      这是负向用例，验证后必须立即 restore（恢复前先停 client/agent）。"
	fi
	exit 0
}

cmd_restore() {
	require_python
	normalize_config_path
	[[ -n "$CASE_ID" ]] || die "缺少 --case <CFG-01..09|all>"
	[[ -e "$CONFIG" ]] || die "config 文件不存在：$CONFIG"

	local backup=""
	if [[ "$CASE_ID" == "all" ]]; then
		# 恢复到最早的备份（测试前基线）；中间态备份保留但不恢复。
		backup="$(python3 - "$CONFIG" <<'PY'
import glob, os, sys
items = [p for p in glob.glob(sys.argv[1] + ".bak.*") if os.path.isfile(p)]
if not items:
    sys.exit(1)
print(min(items, key=lambda p: os.path.getmtime(p)))
PY
		)" || die "没有找到任何 <config>.bak.* 备份，无法 restore all"
		echo "恢复策略：使用最早的备份作为测试前基线：$backup"
	else
		is_known_case "$CASE_ID" || die "未知用例 '$CASE_ID'（可选 CFG-01..09 或 all）"
		backup="$CONFIG.bak.$CASE_ID"
		[[ -e "$backup" ]] || die "备份不存在：$backup"
	fi

	# 恢复前先验证备份是合法 JSON，避免把坏文件覆盖回去。
	if ! python3 -m json.tool "$backup" >/dev/null 2>&1; then
		die "备份不是合法 JSON，拒绝恢复：$backup"
	fi

	if [[ "$DRY_RUN" == "1" ]]; then
		echo "（--dry-run）将用备份恢复：$backup -> $CONFIG"
		exit 0
	fi

	cp -p "$backup" "$CONFIG"
	if ! cmp -s "$backup" "$CONFIG"; then
		die "恢复校验失败（恢复后与备份不一致）：$backup"
	fi
	rm -f "$backup"

	mkdir -p "$EVIDENCE_BASE/restore-$CASE_ID"
	{
		echo "case: $CASE_ID"
		echo "phase: restore"
		echo "date_utc: $(date -u +%Y-%m-%dT%H:%M:%SZ)"
		echo "config: $CONFIG"
		echo "restored_from: $backup"
		echo "git_head: $(git -C "$ROOT" rev-parse HEAD 2>/dev/null || echo unknown)"
	} >"$EVIDENCE_BASE/restore-$CASE_ID/meta.txt"

	echo "已恢复：${CONFIG}（来源：${backup}）"
	echo "证据：$EVIDENCE_BASE/restore-$CASE_ID"
	if [[ "$CASE_ID" == "all" ]]; then
		local remain=0
		for b in "$CONFIG".bak.*; do
			[[ -e "$b" ]] || continue
			if [[ "$remain" -eq 0 ]]; then
				echo "提示：其余中间态备份仍保留，确认无需回滚后可手动删除："
			fi
			remain=$((remain + 1))
			echo "  - $b"
		done
		[[ "$remain" -eq 0 ]] && echo "提示：所有备份均已恢复，无残留备份。"
	fi
	echo ""
	echo "提醒：恢复后同样需要重启 client/agent 才生效（本脚本不自动重启，见任务书 §12.3）。"
	exit 0
}

# ------------------------------ 参数解析 -----------------------------------
CMD="${1:-}"
[[ -n "$CMD" ]] || {
	usage
	exit 2
}
shift || true

case "$CMD" in
-h | --help | help)
	usage
	exit 0
	;;
list)
	[[ $# -eq 0 ]] || die "list 不接受额外参数"
	cmd_list
	exit 0
	;;
show | apply | restore) : ;;
*)
	die "未知子命令 '$CMD'（可用：list/show/apply/restore）"
	;;
esac

while [[ $# -gt 0 ]]; do
	case "$1" in
	--config)
		[[ $# -ge 2 ]] || die "--config 需要参数值"
		CONFIG="$2"
		shift 2
		;;
	--config=*)
		CONFIG="${1#*=}"
		shift
		;;
	--case)
		[[ $# -ge 2 ]] || die "--case 需要参数值"
		CASE_ID="$2"
		shift 2
		;;
	--case=*)
		CASE_ID="${1#*=}"
		shift
		;;
	--value)
		[[ $# -ge 2 ]] || die "--value 需要参数值"
		VALUE="$2"
		shift 2
		;;
	--value=*)
		VALUE="${1#*=}"
		shift
		;;
	--dry-run)
		DRY_RUN=1
		shift
		;;
	-h | --help)
		usage
		exit 0
		;;
	*)
		die "未知参数 '$1'"
		;;
	esac
done

# 仓库根只用于证据目录与 git 跟踪检查；配置文件通常在工作区，二者可以不同。
export GATE_EVIDENCE_ROOT="$EVIDENCE_ROOT"

case "$CMD" in
show)
	cmd_show
	;;
apply)
	[[ -n "$CASE_ID" ]] || die "apply 需要 --case <CFG-01..09>"
	cmd_apply
	;;
restore)
	cmd_restore
	;;
esac