package caddybifrost

import (
	"net"

	"github.com/caddyserver/caddy/v2"
	"github.com/caddyserver/caddy/v2/caddyconfig/caddyfile"
	"github.com/tunely-eu/caddy-bifrost/internal/netutil"
	"go.uber.org/zap"
)

// ProxyProtocolListenerWrapper consumes an optional PROXY-v2 header and
// exposes the reported source address to the wrapped Caddy listener.
type ProxyProtocolListenerWrapper struct {
	Required bool `json:"required,omitempty"`
	logger   *zap.Logger
}

func (*ProxyProtocolListenerWrapper) CaddyModule() caddy.ModuleInfo {
	return caddy.ModuleInfo{
		ID:  "caddy.listeners.bifrost_proxy_protocol",
		New: func() caddy.Module { return new(ProxyProtocolListenerWrapper) },
	}
}

func (w *ProxyProtocolListenerWrapper) Provision(ctx caddy.Context) error {
	w.logger = ctx.Logger(w)
	return nil
}

func (w *ProxyProtocolListenerWrapper) WrapListener(listener net.Listener) net.Listener {
	return &proxyProtocolListener{Listener: listener, wrapper: w}
}

func (w *ProxyProtocolListenerWrapper) UnmarshalCaddyfile(d *caddyfile.Dispenser) error {
	d.Next()
	if d.NextArg() {
		return d.ArgErr()
	}
	for d.NextBlock(0) {
		if d.Val() != "required" || !d.NextArg() {
			return d.ArgErr()
		}
		value := d.Val()
		if value != "true" && value != "false" {
			return d.Errf("required must be true or false")
		}
		w.Required = value == "true"
		if d.NextArg() {
			return d.ArgErr()
		}
	}
	return nil
}

type proxyProtocolListener struct {
	net.Listener
	wrapper *ProxyProtocolListenerWrapper
}

func (l *proxyProtocolListener) Accept() (net.Conn, error) {
	for {
		conn, err := l.Listener.Accept()
		if err != nil {
			return nil, err
		}
		replay, info, peekErr := netutil.PeekProxyProtocolV2(conn)
		if peekErr != nil {
			_ = conn.Close()
			continue
		}
		if l.wrapper.Required && info == nil {
			_ = conn.Close()
			continue
		}
		if info != nil && info.SourceAddr != nil {
			return netutil.WithRemoteAddr(replay, info.SourceAddr), nil
		}
		return replay, nil
	}
}

var (
	_ caddy.Provisioner     = (*ProxyProtocolListenerWrapper)(nil)
	_ caddy.ListenerWrapper = (*ProxyProtocolListenerWrapper)(nil)
	_ caddyfile.Unmarshaler = (*ProxyProtocolListenerWrapper)(nil)
)
