package pico

// Pico 渠道的容量与性能参数。
//
// 这些是**内部固化的常量**：不读取任何配置、不新增 config 字段，
// chagent 启动即按最优值运行。外部只需回退 chagent 二进制即可回退全部改动。
//
// 设计依据（见《client-10倍提升-一次性执行方案》§5.1/§5.2）：
//   - 出站限流：通用渠道默认 10 msg/s，pico 提至 200 msg/s（突发 100），
//     消除"回合完成"消息在渠道 worker 上的排队瓶颈；
//   - 渠道分片：pico 按 chatID 哈希拆为 8 个 worker，不同会话互不阻塞，
//     同一 chat 仍落在同一分片从而保序；
//   - 每连接写队列 4096：慢消费者只影响自己的连接，不再阻塞广播协程；
//   - 读帧缓冲 16384：降低高频小帧下的 syscall/扩容开销。
const (
	// PicoOutboundRate 是 pico 渠道 worker 的平均出站速率（msg/s）。
	// 单位是"每个 worker 分片"，与 PicoWorkerShards 独立生效。
	PicoOutboundRate = 200
	// PicoOutboundBurst 是令牌桶突发容量（不改变平均速率）。
	PicoOutboundBurst = 100
	// PicoWorkerShards 是 pico 渠道的出站 worker 分片数，其他渠道恒为 1。
	PicoWorkerShards = 8
	// PicoWriteQueue 是每条 WebSocket 连接的发送队列容量上限。
	PicoWriteQueue = 4096
	// PicoRecvBuffer 是 WebSocket 升级与读帧使用的缓冲区大小。
	PicoRecvBuffer = 16384
	// PicoMaxInboundFrameBytes 是单条入站 WebSocket 帧的最大字节数。
	// gorilla/websocket 默认不限制读帧大小，持有 token 的客户端可发送超大帧
	// 造成内存放大；这里统一设置 16 MiB 上限。
	PicoMaxInboundFrameBytes = 16 << 20
)

// OutboundRateLimit 把 pico 内部固化的出站限流参数暴露给 channels.Manager。
//
// channels 包不能反向导入 pico（pico 依赖 channels.BaseChannel），因此通过
// 这个可选接口传递常量，避免配置字段与循环依赖。
func (c *PicoChannel) OutboundRateLimit() (ratePerSecond float64, burst int) {
	return PicoOutboundRate, PicoOutboundBurst
}

// OutboundWorkerShards 返回 pico 渠道的出站 worker 分片数。
func (c *PicoChannel) OutboundWorkerShards() int {
	return PicoWorkerShards
}
