package netutil

import (
	"bytes"
	"crypto/tls"
	"io"
	"net"
	"testing"
	"time"
)

func TestPeekClientHelloServerNamePreservesBytes(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer clientConn.Close()

	type result struct {
		serverName string
		conn       net.Conn
		err        error
	}
	results := make(chan result, 1)
	go func() {
		serverName, replayConn, err := PeekClientHelloServerName(serverConn)
		results <- result{serverName: serverName, conn: replayConn, err: err}
	}()

	client := tls.Client(clientConn, &tls.Config{
		MinVersion:         tls.VersionTLS12,
		ServerName:         "home.example.com",
		InsecureSkipVerify: true,
	})
	handshakeDone := make(chan error, 1)
	go func() {
		handshakeDone <- client.Handshake()
	}()

	select {
	case got := <-results:
		if got.err != nil {
			t.Fatalf("PeekClientHelloServerName: %v", got.err)
		}
		if got.serverName != "home.example.com" {
			t.Fatalf("serverName = %q", got.serverName)
		}
		buf := make([]byte, 1)
		if _, err := got.conn.Read(buf); err != nil {
			t.Fatalf("read replayed client hello byte: %v", err)
		}
		if buf[0] != 0x16 {
			t.Fatalf("first replayed byte = %#x", buf[0])
		}
		_ = got.conn.Close()
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for client hello")
	}

	select {
	case <-handshakeDone:
	case <-time.After(2 * time.Second):
		t.Fatal("client handshake did not unblock")
	}
}

func TestPeekProxyProtocolV2PreservesOptionalPayload(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	payload := []byte("hello")
	go func() {
		_, _ = clientConn.Write(payload)
	}()

	replay, info, err := PeekProxyProtocolV2(serverConn)
	if err != nil {
		t.Fatalf("PeekProxyProtocolV2: %v", err)
	}
	if info != nil {
		t.Fatalf("expected no proxy info, got %+v", info)
	}
	got := make([]byte, len(payload))
	_, err = io.ReadFull(replay, got)
	if err != nil {
		t.Fatalf("read replayed payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("replayed payload = %q, want %q", got, payload)
	}
}

func TestPeekProxyProtocolV2ParsesSourceAndDestination(t *testing.T) {
	serverConn, clientConn := net.Pipe()
	defer serverConn.Close()
	defer clientConn.Close()

	source := &net.TCPAddr{IP: net.ParseIP("192.0.2.10"), Port: 1234}
	destination := &net.TCPAddr{IP: net.ParseIP("198.51.100.20"), Port: 443}
	header := BuildProxyProtocolV2(source, destination)
	payload := []byte("tls")
	go func() {
		_, _ = clientConn.Write(append(header, payload...))
	}()

	replay, info, err := PeekProxyProtocolV2(serverConn)
	if err != nil {
		t.Fatalf("PeekProxyProtocolV2: %v", err)
	}
	if info == nil || info.SourceAddr.String() != source.String() || info.DestAddr.String() != destination.String() {
		t.Fatalf("proxy info = %+v, want source=%s destination=%s", info, source, destination)
	}
	got := make([]byte, len(payload))
	_, err = io.ReadFull(replay, got)
	if err != nil {
		t.Fatalf("read payload: %v", err)
	}
	if !bytes.Equal(got, payload) {
		t.Fatalf("payload = %q, want %q", got, payload)
	}
}
