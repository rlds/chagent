// Package constants 提供整个代码库共享的常量。
package constants

// internalChannels 定义用于内部通信的频道，
// 这些频道不应暴露给外部用户，也不应被记录为最后活跃频道。
var internalChannels = map[string]struct{}{
	"cli":      {},
	"system":   {},
	"subagent": {},
}

// execAllowedChannels 是允许在 allow_remote=false 时执行本地命令的频道。
// pico 是 Chess 客户端与本地 Agent 之间的本地通信通道，不属于外部
// webhook 通道，因此不套用远程 channel 的 exec 限制。
var execAllowedChannels = map[string]struct{}{
	"cli":      {},
	"system":   {},
	"subagent": {},
	"pico":     {},
}

// IsInternalChannel 判断该频道是否为内部频道，是则返回 true。
func IsInternalChannel(channel string) bool {
	_, found := internalChannels[channel]
	return found
}

// IsExecAllowedChannel 判断该频道是否允许在 allow_remote=false 时执行命令。
// pico 是本地客户端通道，不视为外部远程通道。
func IsExecAllowedChannel(channel string) bool {
	_, found := execAllowedChannels[channel]
	return found
}
