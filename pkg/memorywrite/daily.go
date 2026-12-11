// Chagent - 超轻量级个人 AI agent
// License: MIT
//
// Copyright (c) 2026 Chagent contributors

package memorywrite

import (
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/rlds/chagent/pkg/fileutil"
)

// DailyMaxBytes 是单个日报分片（memory/YYYYMM/YYYYMMDD*.md）的字节上限。
//
// 当日内容超过上限时按分片继续写入：基础文件为 YYYYMMDD.md，后续分片为
// YYYYMMDD-2.md、YYYYMMDD-3.md……，不丢弃历史内容。
const DailyMaxBytes = 64 * 1024

var (
	dailyPartPattern = regexp.MustCompile(`^\d{8}-(\d+)\.md$`)
	dailyPathPattern = regexp.MustCompile(`(^|/)memory/\d{6}/\d{8}(?:-\d+)?\.md$`)
)

// IsDailyNotePath 判断 path 是否为日报基础文件或分片文件。
func IsDailyNotePath(path string) bool {
	return dailyPathPattern.MatchString(filepath.ToSlash(path))
}

// DailyBasePath 返回日报分片对应的基础文件路径（去掉 -N 后缀）。
func DailyBasePath(path string) string {
	dir := filepath.Dir(path)
	name := filepath.Base(path)
	if dailyPartPattern.MatchString(name) {
		stem := strings.TrimSuffix(name, ".md")
		if idx := strings.LastIndex(stem, "-"); idx > 0 {
			stem = stem[:idx]
		}
		return filepath.Join(dir, stem+".md")
	}
	return path
}

// DailyPartPaths 返回日报基础文件及现有分片，按基础文件、-2、-3... 排序。
// 只返回实际存在的普通文件；基础文件不存在时可能返回空列表。
func DailyPartPaths(basePath string) []string {
	dir := filepath.Dir(basePath)
	baseName := filepath.Base(basePath)
	stem := strings.TrimSuffix(baseName, ".md")
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil
	}
	type part struct {
		path   string
		index  int
		exists bool
	}
	var parts []part
	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		index := 0
		switch {
		case name == baseName:
			index = 1
		case dailyPartPattern.MatchString(name):
			if !strings.HasPrefix(name, stem+"-") {
				continue
			}
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, stem+"-"), ".md"))
			if err != nil {
				continue
			}
			index = n
		default:
			continue
		}
		info, err := entry.Info()
		if err != nil || !info.Mode().IsRegular() {
			continue
		}
		parts = append(parts, part{path: filepath.Join(dir, name), index: index, exists: true})
	}
	sort.Slice(parts, func(i, j int) bool { return parts[i].index < parts[j].index })
	out := make([]string, 0, len(parts))
	for _, item := range parts {
		if item.exists {
			out = append(out, item.path)
		}
	}
	return out
}

// ReadDailyParts 读取日报基础文件及全部分片，按分片顺序拼接。
func ReadDailyParts(basePath string) string {
	parts := DailyPartPaths(basePath)
	if len(parts) == 0 {
		return ""
	}
	var sb strings.Builder
	for _, path := range parts {
		data, err := os.ReadFile(path)
		if err != nil {
			continue
		}
		sb.Write(data)
	}
	return sb.String()
}

// AppendDaily 在 memory 写锁内追加日报内容，超过 DailyMaxBytes 时自动新建分片。
func AppendDaily(workspace, path, suffix string, opts Options) error {
	return AppendDailyWithLimit(workspace, path, suffix, DailyMaxBytes, opts)
}

// AppendDailyWithLimit 与 AppendDaily 相同，但可指定单个分片的字节上限。
//
// 选择顺序：基础文件（有空间时）→ 已有分片（按 -2、-3...）→ 新建下一个分片。
// 单次追加内容本身超过上限时会继续拆分到多个分片；历史分片不会被裁剪或丢弃。
func AppendDailyWithLimit(workspace, path, suffix string, maxBytes int, opts Options) error {
	if maxBytes <= 0 {
		maxBytes = DailyMaxBytes
	}
	resolved, err := ResolveMemoryPath(workspace, path)
	if err != nil {
		return fmt.Errorf("拒绝写入 memory 文件：%w", err)
	}
	base := DailyBasePath(resolved)
	splitLegacyOversizedBase(base, maxBytes)

	// 小追加优先整段落入已有分片或新建分片，避免把一行/一条记录切开。
	if len(suffix) <= maxBytes {
		target, room := firstDailyTarget(base, maxBytes, len(suffix))
		if target == "" || room < len(suffix) {
			target = nextDailyPartPath(base)
		}
		if err := appendDailyFile(workspace, target, suffix, opts); err == nil {
			return nil
		} else if !isSizeError(err) {
			return err
		}
	}

	remaining := []byte(suffix)
	for len(remaining) > 0 {
		target, room := firstDailyTarget(base, maxBytes, 1)
		if target == "" || room <= 0 {
			target = nextDailyPartPath(base)
			room = maxBytes
		}
		chunk := nextDailyChunk(remaining, room)
		if len(chunk) == 0 {
			// 剩余空间不足以放下一个完整 UTF-8 rune：新建分片容纳。
			target = nextDailyPartPath(base)
			chunk = nextDailyChunk(remaining, maxBytes)
		}
		if len(chunk) == 0 {
			return fmt.Errorf("日报分片写入失败：无法切分追加内容")
		}
		if err := appendDailyFile(workspace, target, string(chunk), opts); err != nil {
			if !isSizeError(err) {
				return err
			}
			// 并发写满/竞争：清理后重试下一个分片。
			continue
		}
		remaining = remaining[len(chunk):]
	}
	return nil
}

// firstDailyTarget 返回第一个剩余空间不小于 required 的分片及其剩余字节数。
func firstDailyTarget(base string, maxBytes, required int) (string, int) {
	targets := DailyPartPaths(base)
	if len(targets) == 0 {
		return base, maxBytes
	}
	for _, target := range targets {
		info, err := os.Stat(target)
		if err != nil {
			continue
		}
		room := maxBytes - int(info.Size())
		if room >= required && room > 0 {
			return target, room
		}
	}
	return "", 0
}

// nextDailyChunk 从 content 取出不超过 room 字节、尽量按行对齐的一段。
func nextDailyChunk(content []byte, room int) []byte {
	if room <= 0 || len(content) == 0 {
		return nil
	}
	if len(content) <= room {
		return content
	}
	chunk := content[:room]
	// 优先在最后一个换行处切开，避免切断行；没有换行时按字节切并跳过半个 UTF-8。
	if idx := bytesLastIndexByte(chunk, '\n'); idx >= 0 {
		return chunk[:idx+1]
	}
	// 无换行时按字节切，去掉末尾不完整的 UTF-8 rune，避免跨分片产生乱码。
	for len(chunk) > 0 {
		r, size := utf8.DecodeLastRune(chunk)
		if r == utf8.RuneError && size == 1 {
			chunk = chunk[:len(chunk)-1]
			continue
		}
		break
	}
	return chunk
}

func bytesLastIndexByte(data []byte, b byte) int {
	for i := len(data) - 1; i >= 0; i-- {
		if data[i] == b {
			return i
		}
	}
	return -1
}

// splitLegacyOversizedBase 把历史遗留的超大基础日报拆成多个分片。
// 只在没有已有分片时执行，避免重排现有分片；拆分保持原内容顺序。
func splitLegacyOversizedBase(base string, maxBytes int) {
	parts := DailyPartPaths(base)
	if len(parts) != 1 || parts[0] != base {
		return
	}
	info, err := os.Stat(base)
	if err != nil || info.Size() <= int64(maxBytes) {
		return
	}
	data, err := os.ReadFile(base)
	if err != nil || len(data) == 0 {
		return
	}
	chunks := splitDailyChunks(data, maxBytes)
	if len(chunks) <= 1 {
		return
	}
	_ = fileutil.WriteFileAtomic(base, chunks[0], 0o600)
	stem := strings.TrimSuffix(base, ".md")
	for i := 1; i < len(chunks); i++ {
		path := fmt.Sprintf("%s-%d.md", stem, i+1)
		_ = fileutil.WriteFileAtomic(path, chunks[i], 0o600)
	}
}

func splitDailyChunks(data []byte, maxBytes int) [][]byte {
	var chunks [][]byte
	for len(data) > 0 {
		chunk := nextDailyChunk(data, maxBytes)
		if len(chunk) == 0 {
			break
		}
		chunks = append(chunks, chunk)
		data = data[len(chunk):]
	}
	return chunks
}

func appendDailyFile(workspace, path, suffix string, opts Options) error {
	return Update(workspace, path, func(current []byte) ([]byte, error) {
		next := make([]byte, 0, len(current)+len(suffix))
		next = append(next, current...)
		next = append(next, suffix...)
		return next, nil
	}, opts)
}

func nextDailyPartPath(base string) string {
	dir := filepath.Dir(base)
	stem := strings.TrimSuffix(filepath.Base(base), ".md")
	if _, err := os.Stat(base); os.IsNotExist(err) {
		return base
	}
	maxIndex := 1
	for _, path := range DailyPartPaths(base) {
		name := filepath.Base(path)
		if dailyPartPattern.MatchString(name) {
			n, err := strconv.Atoi(strings.TrimSuffix(strings.TrimPrefix(name, stem+"-"), ".md"))
			if err == nil && n > maxIndex {
				maxIndex = n
			}
		}
	}
	return filepath.Join(dir, fmt.Sprintf("%s-%d.md", stem, maxIndex+1))
}

func isSizeError(err error) bool {
	var sizeErr *SizeError
	return errors.As(err, &sizeErr)
}
