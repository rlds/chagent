package openai_compat

import (
	"errors"
	"fmt"
	"io"
	"time"
)

// errResponseBodyIdleTimeout 表示非流式响应体在收到首字节后长时间没有新数据。
// 使用独立错误类型，便于调用方/测试稳定识别，而不依赖错误文案。
var errResponseBodyIdleTimeout = errors.New("response body read idle timeout")

// responseBodyIdleTimeoutBody 只约束“首字节之后”的读取空闲时间。
//
// 首字节之前不启动计时器：部分 OpenAI 兼容上游会先完成模型生成，再一次性
// 写出响应体；在首字节前设置较短超时会误杀正常的长生成请求。
//
// 首字节之后，非流式响应体应在很短时间内传完；若长时间无数据，关闭底层
// body 让阻塞中的 Read 立即返回，避免 Agent turn 静默卡住。
type responseBodyIdleTimeoutBody struct {
	body      io.ReadCloser
	timeout   time.Duration
	onTimeout func()

	started bool
}

func newResponseBodyIdleTimeoutBody(body io.ReadCloser, timeout time.Duration, onTimeout func()) io.ReadCloser {
	if body == nil || timeout <= 0 {
		return body
	}
	return &responseBodyIdleTimeoutBody{body: body, timeout: timeout, onTimeout: onTimeout}
}

func (b *responseBodyIdleTimeoutBody) Read(p []byte) (int, error) {
	if b == nil || b.body == nil {
		return 0, io.EOF
	}

	// 首字节前不设超时，避免上游仍在生成时误判。
	if !b.started {
		n, err := b.body.Read(p)
		if n > 0 {
			b.started = true
		}
		return n, err
	}

	timer := time.AfterFunc(b.timeout, func() {
		if b.onTimeout != nil {
			b.onTimeout()
		}
		_ = b.body.Close()
	})
	n, err := b.body.Read(p)
	if !timer.Stop() {
		// 计时器已经触发并关闭了 body。即使本次读到了部分数据，也返回
		// 超时错误，避免把不完整响应交给 JSON 解析器后产生更隐蔽的问题。
		if err == nil {
			err = errResponseBodyIdleTimeout
		} else {
			err = fmt.Errorf("%w: %v", errResponseBodyIdleTimeout, err)
		}
	}
	return n, err
}

func (b *responseBodyIdleTimeoutBody) Close() error {
	if b == nil || b.body == nil {
		return nil
	}
	return b.body.Close()
}
