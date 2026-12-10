package fstools

import (
	"errors"
	"fmt"
	"io/fs"
	"strings"
)

// T-AUTO-04：edit_file{mode:"patch"} 多文件/多 hunk 补丁。
//
// 补丁文本是面向模型的高 token 效率格式（与 DSH apply_patch 同构）：
//
//	*** Begin Patch
//	*** Update File: path/to/a.go
//	@@
//	 上下文行
//	-旧行
//	+新行
//	*** Add File: path/to/new.go
//	+第一行
//	+第二行
//	*** Delete File: path/to/old.go
//	*** End Patch
//
// 约束：
//   - 路径沿用 edit_file 的沙箱/白名单护栏；
//   - memory/ 路径必须走 memory_edit/写入护栏，patch 模式拒绝；
//   - 所有文件先在内存中应用并校验，再按顺序写入；任一写入失败时回滚已写文件；
//   - old 行必须能在目标文件当前位置精确匹配，否则整份补丁拒绝（不留半成品）。

type patchOpKind int

const (
	patchOpUpdate patchOpKind = iota
	patchOpAdd
	patchOpDelete
)

type patchHunk struct {
	lines []patchHunkLine
}

type patchHunkLine struct {
	prefix byte // ' ', '-', '+'
	text   string
}

type patchOp struct {
	kind  patchOpKind
	path  string
	hunks []patchHunk
	lines []string // Add File 的内容行
}

type patchFileResult struct {
	path    string
	kind    patchOpKind
	before  []byte
	after   []byte
	added   int
	removed int
}

// parseApplyPatch 解析 apply_patch 风格补丁。
func parseApplyPatch(text string) ([]patchOp, error) {
	text = strings.ReplaceAll(text, "\r\n", "\n")
	rawLines := strings.Split(text, "\n")
	var ops []patchOp
	seenBegin, seenEnd := false, false
	var current *patchOp
	var hunk *patchHunk

	flushHunk := func() {
		if current == nil || hunk == nil {
			return
		}
		if len(hunk.lines) > 0 {
			current.hunks = append(current.hunks, *hunk)
		}
		hunk = nil
	}
	flushOp := func() {
		flushHunk()
		if current != nil {
			ops = append(ops, *current)
			current = nil
		}
	}

	for _, raw := range rawLines {
		line := strings.TrimSuffix(raw, "\r")
		trimmed := strings.TrimSpace(line)
		switch {
		case trimmed == "*** Begin Patch":
			if seenBegin {
				return nil, errors.New("补丁格式错误：重复的 *** Begin Patch")
			}
			seenBegin = true
			continue
		case trimmed == "*** End Patch":
			flushOp()
			seenEnd = true
			continue
		case strings.HasPrefix(trimmed, "*** Update File:"):
			flushOp()
			path := strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Update File:"))
			if path == "" {
				return nil, errors.New("补丁格式错误：*** Update File 缺少路径")
			}
			current = &patchOp{kind: patchOpUpdate, path: path}
			continue
		case strings.HasPrefix(trimmed, "*** Add File:"):
			flushOp()
			path := strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Add File:"))
			if path == "" {
				return nil, errors.New("补丁格式错误：*** Add File 缺少路径")
			}
			current = &patchOp{kind: patchOpAdd, path: path}
			continue
		case strings.HasPrefix(trimmed, "*** Delete File:"):
			flushOp()
			path := strings.TrimSpace(strings.TrimPrefix(trimmed, "*** Delete File:"))
			if path == "" {
				return nil, errors.New("补丁格式错误：*** Delete File 缺少路径")
			}
			current = &patchOp{kind: patchOpDelete, path: path}
			continue
		case strings.HasPrefix(trimmed, "@@"):
			if current == nil || current.kind != patchOpUpdate {
				return nil, errors.New("补丁格式错误：@@ 只能出现在 *** Update File 之后")
			}
			flushHunk()
			hunk = &patchHunk{}
			continue
		}

		if current == nil {
			if trimmed == "" {
				continue
			}
			return nil, errors.New("补丁格式错误：内容必须位于 *** Update/Add/Delete File 之后")
		}

		switch current.kind {
		case patchOpAdd:
			if line == "" {
				current.lines = append(current.lines, "")
				continue
			}
			if line[0] != '+' {
				return nil, fmt.Errorf("补丁格式错误：Add File 行必须以 + 开头：%q", line)
			}
			current.lines = append(current.lines, line[1:])
		case patchOpDelete:
			if trimmed != "" {
				return nil, fmt.Errorf("补丁格式错误：Delete File 不应包含内容行：%q", line)
			}
		case patchOpUpdate:
			if hunk == nil {
				hunk = &patchHunk{}
			}
			if line == "" {
				// 空行视为空上下文行（模型书写补丁时常见）。
				hunk.lines = append(hunk.lines, patchHunkLine{prefix: ' ', text: ""})
				continue
			}
			switch line[0] {
			case ' ', '-', '+':
				hunk.lines = append(hunk.lines, patchHunkLine{prefix: line[0], text: line[1:]})
			case '\\':
				// "\ No newline at end of file" 标记：忽略。
				continue
			default:
				return nil, fmt.Errorf("补丁格式错误：更新行必须以空格、- 或 + 开头：%q", line)
			}
		}
	}
	if !seenBegin {
		return nil, errors.New("补丁格式错误：缺少 *** Begin Patch")
	}
	if !seenEnd {
		return nil, errors.New("补丁格式错误：缺少 *** End Patch")
	}
	flushOp()
	if len(ops) == 0 {
		return nil, errors.New("补丁为空：至少需要一个 Update/Add/Delete File")
	}
	return ops, nil
}

// applyPatchOps 在内存中应用全部操作，再写入磁盘；失败时回滚已写入文件。
func applyPatchOps(sysFs fileSystem, workspace string, ops []patchOp) ([]patchFileResult, error) {
	seenPaths := make(map[string]struct{}, len(ops))
	results := make([]patchFileResult, 0, len(ops))

	for _, op := range ops {
		if _, exists := seenPaths[op.path]; exists {
			return nil, fmt.Errorf("补丁冲突：同一文件出现多次操作：%s", op.path)
		}
		seenPaths[op.path] = struct{}{}
		if _, isMemory, err := resolveMemoryGuardPath(workspace, op.path); err != nil {
			return nil, err
		} else if isMemory {
			return nil, fmt.Errorf("补丁拒绝修改 memory 路径：%s（请用 memory_edit 或 mode:\"replace\"）", op.path)
		}
	}

	for _, op := range ops {
		result := patchFileResult{path: op.path, kind: op.kind}
		original, readErr := sysFs.ReadFile(op.path)
		if op.kind == patchOpAdd {
			if readErr == nil {
				return nil, fmt.Errorf("补丁冲突：Add File 目标已存在：%s", op.path)
			}
			if !errors.Is(readErr, fs.ErrNotExist) {
				return nil, fmt.Errorf("补丁读取失败：%s：%w", op.path, readErr)
			}
			result.after = addFileContent(op.lines)
			result.added = len(op.lines)
		} else {
			if readErr != nil {
				return nil, fmt.Errorf("补丁读取失败：%s：%w", op.path, readErr)
			}
			result.before = original
			if op.kind == patchOpDelete {
				result.removed = len(splitPatchLines(original))
			} else {
				after, added, removed, err := applyUpdateHunks(original, op.hunks)
				if err != nil {
					return nil, fmt.Errorf("补丁冲突：%s：%w", op.path, err)
				}
				result.after = after
				result.added, result.removed = added, removed
			}
		}
		results = append(results, result)
	}

	// 写入阶段：按补丁顺序写；任一失败回滚已写文件（原子性尽力保证）。
	written := make([]int, 0, len(results))
	for i := range results {
		result := &results[i]
		var writeErr error
		if result.kind == patchOpDelete {
			writeErr = sysFs.RemoveFile(result.path)
		} else {
			writeErr = sysFs.WriteFile(result.path, result.after)
		}
		if writeErr != nil {
			rollbackErrs := rollbackPatchWrites(sysFs, results, written)
			msg := fmt.Sprintf("补丁写入失败：%s：%v", result.path, writeErr)
			if len(rollbackErrs) > 0 {
				msg += "；回滚失败：" + strings.Join(rollbackErrs, "；")
			} else {
				msg += "；已回滚已写入文件"
			}
			return nil, errors.New(msg)
		}
		written = append(written, i)
	}
	return results, nil
}

func rollbackPatchWrites(sysFs fileSystem, results []patchFileResult, written []int) []string {
	var errs []string
	for i := len(written) - 1; i >= 0; i-- {
		result := results[written[i]]
		var err error
		if result.before == nil {
			err = sysFs.RemoveFile(result.path)
		} else {
			err = sysFs.WriteFile(result.path, result.before)
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("%s: %v", result.path, err))
		}
	}
	return errs
}

// applyUpdateHunks 对文件内容按顺序应用多个 hunk。
func applyUpdateHunks(content []byte, hunks []patchHunk) ([]byte, int, int, error) {
	if len(hunks) == 0 {
		return nil, 0, 0, errors.New("Update File 缺少 hunk 内容")
	}
	// 统一按 LF 匹配/应用，保留原文件 CRLF 风格，避免 Windows 换行文件无法匹配。
	crlf := strings.Contains(string(content), "\r\n")
	normalized := content
	if crlf {
		normalized = []byte(strings.ReplaceAll(string(content), "\r\n", "\n"))
	}
	lines, trailingNewline := splitPatchLinesWithEOF(normalized)
	cursor := 0
	added, removed := 0, 0

	for _, hunk := range hunks {
		var oldSeq, newSeq []string
		hasContext := false
		for _, line := range hunk.lines {
			switch line.prefix {
			case ' ':
				oldSeq = append(oldSeq, line.text)
				newSeq = append(newSeq, line.text)
				hasContext = true
			case '-':
				oldSeq = append(oldSeq, line.text)
				removed++
			case '+':
				newSeq = append(newSeq, line.text)
				added++
			}
		}
		if len(oldSeq) == 0 && len(newSeq) == 0 {
			return nil, 0, 0, errors.New("hunk 为空")
		}

		matchAt := -1
		if len(oldSeq) == 0 {
			matchAt = cursor
		} else {
			var matches []int
			for i := cursor; i+len(oldSeq) <= len(lines); i++ {
				ok := true
				for j := range oldSeq {
					if lines[i+j] != oldSeq[j] {
						ok = false
						break
					}
				}
				if ok {
					matches = append(matches, i)
					if hasContext {
						// 有上下文锚点时取最近一个匹配即可，避免对重复代码块过度严格。
						break
					}
				}
			}
			if len(matches) == 0 {
				return nil, 0, 0, fmt.Errorf("未找到 hunk 期望的旧内容（行 %d 之后）", cursor+1)
			}
			if len(matches) > 1 {
				return nil, 0, 0, fmt.Errorf("hunk 旧内容在文件中出现多次，无法唯一确定位置（行 %d 之后）", cursor+1)
			}
			matchAt = matches[0]
		}

		replaced := make([]string, 0, len(lines)-len(oldSeq)+len(newSeq))
		replaced = append(replaced, lines[:matchAt]...)
		replaced = append(replaced, newSeq...)
		replaced = append(replaced, lines[matchAt+len(oldSeq):]...)
		lines = replaced
		cursor = matchAt + len(newSeq)
	}

	out := joinPatchLinesWithEOF(lines, trailingNewline)
	if crlf {
		out = []byte(strings.ReplaceAll(string(out), "\n", "\r\n"))
	}
	return out, added, removed, nil
}

func addFileContent(lines []string) []byte {
	if len(lines) == 0 {
		return []byte{}
	}
	return []byte(strings.Join(lines, "\n") + "\n")
}

func splitPatchLines(content []byte) []string {
	lines, _ := splitPatchLinesWithEOF(content)
	return lines
}

// splitPatchLinesWithEOF 按行拆分并保留“文件是否以换行结尾”的信息。
func splitPatchLinesWithEOF(content []byte) ([]string, bool) {
	text := string(content)
	if text == "" {
		return nil, false
	}
	trailing := strings.HasSuffix(text, "\n")
	if trailing {
		text = strings.TrimSuffix(text, "\n")
	}
	return strings.Split(text, "\n"), trailing
}

func joinPatchLinesWithEOF(lines []string, trailing bool) []byte {
	if len(lines) == 0 {
		return []byte{}
	}
	out := strings.Join(lines, "\n")
	if trailing {
		out += "\n"
	}
	return []byte(out)
}

// patchResult 构造多文件补丁的模型/用户结果。
func patchResult(results []patchFileResult) *ToolResult {
	var summary strings.Builder
	updates, adds, deletes := 0, 0, 0
	for _, r := range results {
		switch r.kind {
		case patchOpUpdate:
			updates++
		case patchOpAdd:
			adds++
		case patchOpDelete:
			deletes++
		}
	}
	fmt.Fprintf(&summary, "补丁已应用：更新 %d、新增 %d、删除 %d 个文件", updates, adds, deletes)
	for _, r := range results {
		fmt.Fprintf(&summary, "\n- %s %s", patchKindLabel(r.kind), r.path)
		if r.kind == patchOpUpdate {
			fmt.Fprintf(&summary, "（+%d/-%d）", r.added, r.removed)
		}
	}

	// 用户侧保留逐文件 unified diff（有界）；模型侧只给摘要，节省 token。
	var preview strings.Builder
	preview.WriteString(summary.String())
	for _, r := range results {
		if r.kind == patchOpAdd {
			preview.WriteString("\n新增文件：")
			preview.WriteString(r.path)
			continue
		}
		if r.kind == patchOpDelete {
			preview.WriteString("\n删除文件：")
			preview.WriteString(r.path)
			continue
		}
		if diff := DiffResult(r.path, r.before, r.after); diff != nil && diff.ForUser != "" {
			preview.WriteString("\n")
			preview.WriteString(diff.ForUser)
		}
		if preview.Len() > 24*1024 {
			preview.WriteString("\n[diff 预览已截断]")
			break
		}
	}
	return &ToolResult{
		ForLLM:  summary.String(),
		ForUser: preview.String(),
		Silent:  false,
	}
}

func patchKindLabel(kind patchOpKind) string {
	switch kind {
	case patchOpAdd:
		return "新增"
	case patchOpDelete:
		return "删除"
	default:
		return "更新"
	}
}
