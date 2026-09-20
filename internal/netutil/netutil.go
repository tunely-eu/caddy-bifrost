package netutil

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"time"

	"github.com/caddyserver/caddy/v2"
)

var errClientHelloParsed = errors.New("client hello parsed")

var proxyProtocolV2Signature = [12]byte{'\r', '\n', '\r', '\n', 0, '\r', '\n', 'Q', 'U', 'I', 'T', '\n'}

type ProxyProtocolInfo struct {
	SourceAddr net.Addr
	DestAddr   net.Addr
}

// PeekProxyProtocolV2 consumes an optional PROXY protocol v2 header and
// returns a connection that replays bytes when the header is absent.
func PeekProxyProtocolV2(conn net.Conn) (net.Conn, *ProxyProtocolInfo, error) {
	first := make([]byte, 1)
	if n, err := conn.Read(first); err != nil {
		return &prefixConn{Conn: conn, r: io.MultiReader(bytes.NewReader(first[:n]), conn)}, nil, err
	}
	if first[0] != proxyProtocolV2Signature[0] {
		return &prefixConn{Conn: conn, r: io.MultiReader(bytes.NewReader(first), conn)}, nil, nil
	}

	// PROXY v2 is optional on the agent-side listener. Once the first byte
	// matches its signature, use a short deadline so a short application
	// payload beginning with CR is still replayed rather than blocking the
	// stream waiting for a header that is not there.
	_ = conn.SetReadDeadline(time.Now().Add(250 * time.Millisecond))
	rest := make([]byte, 15)
	n, err := io.ReadFull(conn, rest)
	_ = conn.SetReadDeadline(time.Time{})
	prefix := append(first, rest[:n]...)
	if err != nil {
		return &prefixConn{Conn: conn, r: io.MultiReader(bytes.NewReader(prefix), conn)}, nil, nil
	}
	prefix = append(first, rest...)
	if !bytes.Equal(prefix[:12], proxyProtocolV2Signature[:]) || prefix[12]>>4 != 2 {
		return &prefixConn{Conn: conn, r: io.MultiReader(bytes.NewReader(prefix), conn)}, nil, nil
	}
	length := int(binary.BigEndian.Uint16(prefix[14:16]))
	if length > 216 {
		return nil, nil, fmt.Errorf("proxy protocol v2 header is too large")
	}
	body := make([]byte, length)
	if _, err := io.ReadFull(conn, body); err != nil {
		return nil, nil, err
	}
	info := &ProxyProtocolInfo{}
	if prefix[12]&0x0f == 0x01 {
		if length < 12 {
			return nil, nil, fmt.Errorf("proxy protocol v2 IPv4 header is truncated")
		}
		info.SourceAddr = &net.TCPAddr{IP: net.IPv4(body[0], body[1], body[2], body[3]), Port: int(binary.BigEndian.Uint16(body[8:10]))}
		info.DestAddr = &net.TCPAddr{IP: net.IPv4(body[4], body[5], body[6], body[7]), Port: int(binary.BigEndian.Uint16(body[10:12]))}
	} else if prefix[12]&0x0f == 0x02 {
		if length < 36 {
			return nil, nil, fmt.Errorf("proxy protocol v2 IPv6 header is truncated")
		}
		info.SourceAddr = &net.TCPAddr{IP: append(net.IP(nil), body[:16]...), Port: int(binary.BigEndian.Uint16(body[32:34]))}
		info.DestAddr = &net.TCPAddr{IP: append(net.IP(nil), body[16:32]...), Port: int(binary.BigEndian.Uint16(body[34:36]))}
	}
	return conn, info, nil
}

// BuildProxyProtocolV2 builds a fresh address header for a forwarded stream.
func BuildProxyProtocolV2(source, destination net.Addr) []byte {
	src, srcOK := source.(*net.TCPAddr)
	dst, dstOK := destination.(*net.TCPAddr)
	if !srcOK || !dstOK || src == nil || dst == nil {
		return buildProxyHeader(0x00, nil)
	}
	if src.IP.To4() != nil && dst.IP.To4() != nil {
		body := make([]byte, 12)
		copy(body[0:4], src.IP.To4())
		copy(body[4:8], dst.IP.To4())
		binary.BigEndian.PutUint16(body[8:10], uint16(src.Port))
		binary.BigEndian.PutUint16(body[10:12], uint16(dst.Port))
		return buildProxyHeader(0x11, body)
	}
	if src.IP.To16() != nil && dst.IP.To16() != nil {
		body := make([]byte, 36)
		copy(body[0:16], src.IP.To16())
		copy(body[16:32], dst.IP.To16())
		binary.BigEndian.PutUint16(body[32:34], uint16(src.Port))
		binary.BigEndian.PutUint16(body[34:36], uint16(dst.Port))
		return buildProxyHeader(0x21, body)
	}
	return buildProxyHeader(0x00, nil)
}

func WithRemoteAddr(conn net.Conn, remote net.Addr) net.Conn {
	if conn == nil || remote == nil {
		return conn
	}
	return &remoteAddrConn{Conn: conn, remote: remote}
}

func Prepend(conn net.Conn, prefix []byte) net.Conn {
	if len(prefix) == 0 {
		return conn
	}
	return &prefixConn{Conn: conn, r: io.MultiReader(bytes.NewReader(prefix), conn)}
}

func PrependWrites(conn net.Conn, prefix []byte) net.Conn {
	if len(prefix) == 0 {
		return conn
	}
	return &writePrefixConn{Conn: conn, prefix: append([]byte(nil), prefix...)}
}

type writePrefixConn struct {
	net.Conn
	prefix []byte
	wrote  bool
}

func (c *writePrefixConn) Write(p []byte) (int, error) {
	if !c.wrote {
		for len(c.prefix) > 0 {
			n, err := c.Conn.Write(c.prefix)
			if err != nil {
				return 0, err
			}
			if n == 0 {
				return 0, io.ErrShortWrite
			}
			c.prefix = c.prefix[n:]
		}
		c.wrote = true
	}
	return c.Conn.Write(p)
}

type remoteAddrConn struct {
	net.Conn
	remote net.Addr
}

func (c *remoteAddrConn) RemoteAddr() net.Addr {
	return c.remote
}

func buildProxyHeader(family byte, body []byte) []byte {
	header := make([]byte, 16+len(body))
	copy(header[:12], proxyProtocolV2Signature[:])
	header[12] = 0x21
	header[13] = family
	binary.BigEndian.PutUint16(header[14:16], uint16(len(body)))
	copy(header[16:], body)
	return header
}

func PeekClientHelloServerName(conn net.Conn) (string, net.Conn, error) {
	var replay bytes.Buffer
	peekConn := &readWriteConn{
		Conn: conn,
		r:    io.TeeReader(conn, &replay),
		w:    io.Discard,
	}

	var serverName string
	err := tls.Server(peekConn, &tls.Config{
		MinVersion: tls.VersionTLS12,
		GetConfigForClient: func(hello *tls.ClientHelloInfo) (*tls.Config, error) {
			serverName = hello.ServerName
			return nil, errClientHelloParsed
		},
	}).Handshake()
	replayConn := &prefixConn{
		Conn: conn,
		r:    io.MultiReader(bytes.NewReader(replay.Bytes()), conn),
	}
	if err != nil && !errors.Is(err, errClientHelloParsed) {
		return "", replayConn, err
	}

	return serverName, replayConn, nil
}

type readWriteConn struct {
	net.Conn
	r io.Reader
	w io.Writer
}

func (c *readWriteConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func (c *readWriteConn) Write(p []byte) (int, error) {
	return c.w.Write(p)
}

type prefixConn struct {
	net.Conn
	r io.Reader
}

func (c *prefixConn) Read(p []byte) (int, error) {
	return c.r.Read(p)
}

func DialAddress(ctx context.Context, address string) (net.Conn, error) {
	var dialer net.Dialer
	network, target := SplitAddress(address)
	return dialer.DialContext(ctx, network, target)
}

func ListenCaddy(ctx context.Context, address string) (net.Listener, error) {
	networkAddress, err := caddy.ParseNetworkAddress(address)
	if err != nil {
		return nil, err
	}
	if networkAddress.PortRangeSize() != 1 {
		return nil, fmt.Errorf("listener address %q must resolve to exactly one listener", address)
	}
	listener, err := networkAddress.Listen(ctx, 0, net.ListenConfig{})
	if err != nil {
		return nil, err
	}
	streamListener, ok := listener.(net.Listener)
	if !ok {
		if closer, ok := listener.(io.Closer); ok {
			_ = closer.Close()
		}
		return nil, fmt.Errorf("listener address %q did not create a stream listener", address)
	}
	return streamListener, nil
}

func SplitAddress(address string) (string, string) {
	switch {
	case strings.HasPrefix(address, "unix//"):
		return "unix", strings.TrimPrefix(address, "unix//")
	case strings.HasPrefix(address, "unix:"):
		return "unix", strings.TrimPrefix(address, "unix:")
	case strings.HasPrefix(address, "tcp//"):
		return "tcp", strings.TrimPrefix(address, "tcp//")
	case strings.HasPrefix(address, "tcp:"):
		return "tcp", strings.TrimPrefix(address, "tcp:")
	default:
		return "tcp", address
	}
}

func CloseOnContext(ctx context.Context, conns ...net.Conn) func() {
	done := make(chan struct{})
	go func() {
		select {
		case <-ctx.Done():
			for _, conn := range conns {
				_ = conn.Close()
			}
		case <-done:
		}
	}()
	return func() {
		close(done)
	}
}
