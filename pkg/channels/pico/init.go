package pico

import (
	"github.com/rlds/chagent/pkg/bus"
	"github.com/rlds/chagent/pkg/channels"
	"github.com/rlds/chagent/pkg/config"
)

func init() {
	channels.RegisterFactory(
		config.ChannelPico,
		func(channelName, channelType string, cfg *config.Config, b *bus.MessageBus) (channels.Channel, error) {
			bc := cfg.Channels[channelName]
			decoded, err := bc.GetDecoded()
			if err != nil {
				return nil, err
			}
			c, ok := decoded.(*config.PicoSettings)
			if !ok {
				return nil, channels.ErrSendFailed
			}
			// 注入 workspace：URL 文件附件落盘到 <workspace>/.chagent/attachments。
			// 私网/域名白名单校验默认关闭：任意 http/https 目标均放行；
			// 仅当 tools.web.private_host_guard_enabled=true 时恢复阻断基线，
			// 并叠加显式 IP/CIDR 白名单（channels.pico.media_download.allowed_hosts）。
			ch, err := NewPicoChannel(
				bc,
				c,
				b,
				WithWorkspace(cfg.WorkspacePath()),
				WithPrivateHostWhitelist(cfg.Tools.Web.PrivateHostWhitelist),
				WithPrivateHostGuardEnabled(cfg.Tools.Web.PrivateHostGuardEnabled),
			)
			if err != nil {
				return nil, err
			}
			if channelName != config.ChannelPico {
				ch.SetName(channelName)
			}
			return ch, nil
		},
	)
	channels.RegisterFactory(
		config.ChannelPicoClient,
		func(channelName, channelType string, cfg *config.Config, b *bus.MessageBus) (channels.Channel, error) {
			bc := cfg.Channels[channelName]
			decoded, err := bc.GetDecoded()
			if err != nil {
				return nil, err
			}
			c, ok := decoded.(*config.PicoClientSettings)
			if !ok {
				return nil, channels.ErrSendFailed
			}
			ch, err := NewPicoClientChannel(bc, c, b)
			if err != nil {
				return nil, err
			}
			if channelName != config.ChannelPicoClient {
				ch.SetName(channelName)
			}
			return ch, nil
		},
	)
}
