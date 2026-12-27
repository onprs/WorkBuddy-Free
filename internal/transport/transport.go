package transport

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"
)

type proxyKey struct{}

// WithProxy selects a proxy identifier for one request context. An empty ID inherits.
func WithProxy(ctx context.Context, id string) context.Context {
	return context.WithValue(ctx, proxyKey{}, id)
}

// ProxyID returns the selected proxy identifier; empty means inherit the default.
func ProxyID(ctx context.Context) string {
	id, _ := ctx.Value(proxyKey{}).(string)
	return id
}

type Pool struct {
	mu      sync.Mutex
	clients map[string]*http.Client
	order   []string
}

func NewPool() *Pool { return &Pool{clients: make(map[string]*http.Client)} }

// ValidateProxyURL validates explicit proxy URLs without exposing credentials.
func ValidateProxyURL(raw string) error {
	if raw == "" || raw == "direct" {
		return nil
	}
	u, err := url.Parse(raw)
	if err != nil || u.Host == "" || u.Opaque != "" {
		return errors.New("invalid proxy URL")
	}
	switch strings.ToLower(u.Scheme) {
	case "http", "https", "socks5", "socks5h":
	default:
		return errors.New("unsupported proxy protocol")
	}
	if u.Fragment != "" || u.RawQuery != "" {
		return errors.New("invalid proxy URL")
	}
	if u.Path != "" && u.Path != "/" {
		return errors.New("invalid proxy URL")
	}
	return nil
}

func (p *Pool) Client(proxyURL string, headerTimeout time.Duration) (*http.Client, error) {
	if err := ValidateProxyURL(proxyURL); err != nil {
		return nil, err
	}
	key := fmt.Sprintf("%s\x00%d", proxyURL, headerTimeout)
	p.mu.Lock()
	defer p.mu.Unlock()
	if client := p.clients[key]; client != nil {
		return client, nil
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}
	tr := &http.Transport{
		ForceAttemptHTTP2: true, MaxIdleConns: 64, MaxIdleConnsPerHost: 8,
		IdleConnTimeout: 90 * time.Second, TLSHandshakeTimeout: 10 * time.Second,
		ResponseHeaderTimeout: headerTimeout,
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
	}
	if proxyURL == "" {
		tr.Proxy = http.ProxyFromEnvironment
		tr.DialContext = dialer.DialContext
	} else if proxyURL == "direct" {
		tr.DialContext = dialer.DialContext
	} else {
		u, _ := url.Parse(proxyURL)
		switch strings.ToLower(u.Scheme) {
		case "http", "https":
			tr.Proxy = http.ProxyURL(u)
			tr.DialContext = dialer.DialContext
		case "socks5", "socks5h":
			tr.DialContext = socksDialContext(dialer, u)
		}
	}
	client := &http.Client{Transport: tr}
	p.clients[key] = client
	p.order = append(p.order, key)
	if len(p.order) > 32 {
		old := p.order[0]
		p.order = p.order[1:]
		if c := p.clients[old]; c != nil {
			if tr, ok := c.Transport.(*http.Transport); ok {
				tr.CloseIdleConnections()
			}
			delete(p.clients, old)
		}
	}
	return client, nil
}

func socksDialContext(d *net.Dialer, proxy *url.URL) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		conn, err := d.DialContext(ctx, "tcp", proxy.Host)
		if err != nil {
			return nil, err
		}
		if deadline, ok := ctx.Deadline(); ok {
			_ = conn.SetDeadline(deadline)
		} else {
			_ = conn.SetDeadline(time.Now().Add(15 * time.Second))
		}
		fail := func(e error) (net.Conn, error) { conn.Close(); return nil, e }
		methods := []byte{0}
		if proxy.User != nil {
			methods = []byte{0, 2}
		}
		if _, err = conn.Write(append([]byte{5, byte(len(methods))}, methods...)); err != nil {
			return fail(err)
		}
		var reply [2]byte
		if _, err = ioReadFull(conn, reply[:]); err != nil {
			return fail(err)
		}
		if reply[0] != 5 || reply[1] == 0xff {
			return fail(errors.New("SOCKS5 proxy authentication negotiation failed"))
		}
		if reply[1] == 2 {
			user := proxy.User.Username()
			password, _ := proxy.User.Password()
			if len(user) > 255 || len(password) > 255 {
				return fail(errors.New("SOCKS5 credentials too long"))
			}
			payload := append([]byte{1, byte(len(user))}, []byte(user)...)
			payload = append(payload, byte(len(password)))
			payload = append(payload, []byte(password)...)
			if _, err = conn.Write(payload); err != nil {
				return fail(err)
			}
			if _, err = ioReadFull(conn, reply[:]); err != nil {
				return fail(err)
			}
			if reply[1] != 0 {
				return fail(errors.New("SOCKS5 proxy authentication failed"))
			}
		}
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return fail(err)
		}
		if strings.EqualFold(proxy.Scheme, "socks5") && net.ParseIP(host) == nil {
			lookupCtx, cancel := context.WithTimeout(ctx, 15*time.Second)
			ips, lookupErr := net.DefaultResolver.LookupIPAddr(lookupCtx, host)
			cancel()
			if lookupErr != nil || len(ips) == 0 {
				if lookupErr == nil {
					lookupErr = errors.New("SOCKS5 destination resolution failed")
				}
				return fail(lookupErr)
			}
			host = ips[0].IP.String()
		}
		portNum, err := net.LookupPort("tcp", port)
		if err != nil {
			return fail(err)
		}
		request := []byte{5, 1, 0}
		ip := net.ParseIP(host)
		if ip4 := ip.To4(); ip4 != nil {
			request = append(request, 1)
			request = append(request, ip4...)
		} else if ip6 := ip.To16(); ip6 != nil {
			request = append(request, 4)
			request = append(request, ip6...)
		} else {
			if len(host) > 255 {
				return fail(errors.New("SOCKS5 destination hostname too long"))
			}
			request = append(request, 3, byte(len(host)))
			request = append(request, host...)
		}
		request = append(request, byte(portNum>>8), byte(portNum))
		if _, err = conn.Write(request); err != nil {
			return fail(err)
		}
		var header [4]byte
		if _, err = ioReadFull(conn, header[:]); err != nil {
			return fail(err)
		}
		if header[0] != 5 || header[1] != 0 {
			return fail(errors.New("SOCKS5 proxy connection failed"))
		}
		var tail int
		switch header[3] {
		case 1:
			tail = 4 + 2
		case 4:
			tail = 16 + 2
		case 3:
			var n [1]byte
			if _, err = ioReadFull(conn, n[:]); err != nil {
				return fail(err)
			}
			tail = int(n[0]) + 2
		default:
			return fail(errors.New("SOCKS5 proxy returned invalid address"))
		}
		buf := make([]byte, tail)
		if _, err = ioReadFull(conn, buf); err != nil {
			return fail(err)
		}
		_ = conn.SetDeadline(time.Time{})
		return conn, nil
	}
}

func ioReadFull(r net.Conn, b []byte) (int, error) { return io.ReadFull(r, b) }
