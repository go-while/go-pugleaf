package nntp

import (
	"context"
	"crypto/tls"
	"fmt"
	"net"
	"strings"

	"golang.org/x/net/proxy"
)

// ProxyType represents the type of proxy connection
type ProxyType string

const (
	ProxyTypeSOCKS4 ProxyType = "socks4"
	ProxyTypeSOCKS5 ProxyType = "socks5"
)

// ProxyDialer provides proxy-aware dialing capabilities for NNTP connections
type ProxyDialer struct {
	config *BackendConfig
}

// NewProxyDialer creates a new proxy dialer based on the backend configuration
func NewProxyDialer(config *BackendConfig) *ProxyDialer {
	return &ProxyDialer{
		config: config,
	}
}

// Dial establishes a connection to the target host, optionally through a proxy
func (pd *ProxyDialer) Dial(network, address string) (net.Conn, error) {
	return pd.DialContext(context.Background(), network, address)
}

// DialContext is Dial that also ends when ctx is done (the dial and the SOCKS negotiation).
func (pd *ProxyDialer) DialContext(ctx context.Context, network, address string) (net.Conn, error) {
	// If proxy is not enabled, use direct connection
	if !pd.config.ProxyEnabled {
		return pd.dialDirect(ctx, network, address)
	}

	switch ProxyType(pd.config.ProxyType) {
	case ProxyTypeSOCKS4:
		return pd.dialSOCKS4(ctx, network, address)
	case ProxyTypeSOCKS5:
		return pd.dialSOCKS5(ctx, network, address)
	default:
		return nil, fmt.Errorf("unsupported proxy type: %s", pd.config.ProxyType)
	}
}

// DialTLS establishes a TLS connection to the target host, optionally through a proxy
func (pd *ProxyDialer) DialTLS(network, address string, tlsConfig *tls.Config) (net.Conn, error) {
	return pd.DialTLSContext(context.Background(), network, address, tlsConfig)
}

// DialTLSContext is DialTLS that also ends when ctx is done (the dial, the SOCKS negotiation
// and the TLS handshake).
func (pd *ProxyDialer) DialTLSContext(parent context.Context, network, address string, tlsConfig *tls.Config) (net.Conn, error) {
	// First establish the connection (direct or through proxy)
	// pd.DialContext() handles all the proxy logic internally
	conn, err := pd.DialContext(parent, network, address)
	if err != nil {
		return nil, err
	}

	// Now wrap the connection (whether direct or proxied) with TLS
	// The handshake is bounded by ConnectTimeout (none when <= 0) and by parent.
	ctx, cancel := context.WithCancel(parent)
	if pd.config.ConnectTimeout > 0 {
		cancel()
		ctx, cancel = context.WithTimeout(parent, pd.config.ConnectTimeout)
	}
	defer cancel()
	tlsConn := tls.Client(conn, tlsConfig)
	if err := tlsConn.HandshakeContext(ctx); err != nil {
		_ = conn.Close()
		if pd.config.ProxyEnabled {
			return nil, fmt.Errorf("TLS handshake failed through %s proxy: %w", pd.config.ProxyType, err)
		}
		return nil, fmt.Errorf("TLS handshake failed: %w", err)
	}

	return tlsConn, nil
}

// dialDirect establishes a direct connection without proxy
func (pd *ProxyDialer) dialDirect(ctx context.Context, network, address string) (net.Conn, error) {
	dialer := &net.Dialer{
		Timeout: pd.config.ConnectTimeout,
	}
	return dialer.DialContext(ctx, network, address)
}

// socksContext returns the context of a SOCKS negotiation: parent, bounded by ConnectTimeout
// (none when <= 0).
func (pd *ProxyDialer) socksContext(parent context.Context) (context.Context, context.CancelFunc) {
	if pd.config.ConnectTimeout > 0 {
		return context.WithTimeout(parent, pd.config.ConnectTimeout)
	}
	return context.WithCancel(parent)
}

// dialSOCKS4 establishes a connection through a SOCKS4 proxy
// Note: golang.org/x/net/proxy doesn't have native SOCKS4 support, so we use SOCKS5 without auth
func (pd *ProxyDialer) dialSOCKS4(parent context.Context, network, address string) (net.Conn, error) {
	proxyAddr := net.JoinHostPort(pd.config.ProxyHost, fmt.Sprintf("%d", pd.config.ProxyPort))

	// SOCKS4 doesn't support authentication, so we use SOCKS5 without auth
	// Most SOCKS4 proxies also support SOCKS5 without authentication (said AI)
	dialer, err := proxy.SOCKS5("tcp", proxyAddr, nil, &net.Dialer{
		Timeout: pd.config.ConnectTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create SOCKS4/5 proxy dialer: %w", err)
	}

	// The SOCKS negotiation is bounded by ConnectTimeout too (none when <= 0).
	if cd, ok := dialer.(proxy.ContextDialer); ok {
		ctx, cancel := pd.socksContext(parent)
		defer cancel()
		return cd.DialContext(ctx, network, address)
	}
	return dialer.Dial(network, address)
}

// dialSOCKS5 establishes a connection through a SOCKS5 proxy (including Tor)
func (pd *ProxyDialer) dialSOCKS5(parent context.Context, network, address string) (net.Conn, error) {
	proxyAddr := net.JoinHostPort(pd.config.ProxyHost, fmt.Sprintf("%d", pd.config.ProxyPort))

	var auth *proxy.Auth
	if pd.config.ProxyUsername != "" {
		auth = &proxy.Auth{
			User:     pd.config.ProxyUsername,
			Password: pd.config.ProxyPassword,
		}
	}

	dialer, err := proxy.SOCKS5("tcp", proxyAddr, auth, &net.Dialer{
		Timeout: pd.config.ConnectTimeout,
	})
	if err != nil {
		return nil, fmt.Errorf("failed to create SOCKS5 proxy dialer: %w", err)
	}

	// The SOCKS negotiation is bounded by ConnectTimeout too (none when <= 0).
	if cd, ok := dialer.(proxy.ContextDialer); ok {
		ctx, cancel := pd.socksContext(parent)
		defer cancel()
		return cd.DialContext(ctx, network, address)
	}
	return dialer.Dial(network, address)
}

// IsOnionAddress checks if the given host is a Tor .onion address
func IsOnionAddress(host string) bool {
	return strings.HasSuffix(strings.ToLower(host), ".onion")
}
