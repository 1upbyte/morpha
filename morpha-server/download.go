package main

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

var reservedPrefixes = func() []netip.Prefix {
	var out []netip.Prefix
	for _, s := range []string{
		"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16", "172.16.0.0/12",
		"192.0.0.0/24", "192.0.2.0/24", "192.88.99.0/24", "192.168.0.0/16", "198.18.0.0/15", "198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4",
		"::/96", "::ffff:0:0/96", "64:ff9b::/96", "64:ff9b:1::/48", "100::/64", "2001::/23", "2001:db8::/32", "2002::/16", "3fff::/20", "fc00::/7", "fe80::/10", "ff00::/8",
	} {
		out = append(out, netip.MustParsePrefix(s))
	}
	return out
}()

func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || !ip.IsGlobalUnicast() {
		return false
	}
	if ip.Is6() && !netip.MustParsePrefix("2000::/3").Contains(ip) {
		return false
	}
	for _, p := range reservedPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

func publicURL(raw string) (*url.URL, error) {
	u, err := url.Parse(raw)
	if err != nil || u == nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" || u.User != nil || u.Fragment != "" || len(raw) > 8192 {
		return nil, errors.New("download URLs must be HTTP(S), without credentials or fragments")
	}
	h := u.Hostname()
	if h == "" || strings.Contains(h, "%") || strings.EqualFold(h, "localhost") || strings.HasSuffix(strings.ToLower(strings.TrimSuffix(h, ".")), ".localhost") || strings.HasSuffix(strings.ToLower(strings.TrimSuffix(h, ".")), ".local") {
		return nil, errors.New("download destination must be public")
	}
	if ip, e := netip.ParseAddr(h); e == nil && !publicIP(ip) {
		return nil, errors.New("download destination must be public")
	}
	return u, nil
}

// Destinations are resolved and pinned before contacting even an admin-configured
// proxy. CONNECT/absolute-form requests use the public IP, never remote DNS.
type publicTransport struct {
	proxy  *url.URL
	lookup func(context.Context, string) ([]netip.Addr, error)
	dial   func(context.Context, string, string) (net.Conn, error)
}

func newDownloadClient(proxy string) (*http.Client, error) {
	t := &publicTransport{lookup: func(ctx context.Context, h string) ([]netip.Addr, error) {
		return net.DefaultResolver.LookupNetIP(ctx, "ip", h)
	}, dial: (&net.Dialer{}).DialContext}
	if proxy != "" {
		p, err := url.Parse(proxy)
		if err != nil || p.Host == "" || (p.Scheme != "http" && p.Scheme != "https" && p.Scheme != "socks5" && p.Scheme != "socks5h") {
			return nil, errors.New("proxy_url must be an HTTP(S) or SOCKS5 proxy URL")
		}
		t.proxy = p
	}
	return &http.Client{Transport: t, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 {
			return errors.New("too many redirects")
		}
		_, err := publicURL(req.URL.String())
		return err
	}}, nil
}

func (t *publicTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	u, err := publicURL(req.URL.String())
	if err != nil {
		return nil, err
	}
	ips, err := t.lookup(req.Context(), u.Hostname())
	if err != nil || len(ips) == 0 {
		return nil, errors.New("cannot resolve download destination")
	}
	for _, ip := range ips {
		if !publicIP(ip) {
			return nil, errors.New("download destination resolves to a non-public address")
		}
	}
	port := u.Port()
	if port == "" {
		if u.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	cloned := req.Clone(req.Context())
	urlCopy := *u
	urlCopy.Host = net.JoinHostPort(ips[0].String(), port)
	cloned.URL = &urlCopy
	cloned.Host = u.Host
	tr := &http.Transport{DialContext: t.dial, DisableKeepAlives: true, DisableCompression: true, TLSClientConfig: &tls.Config{ServerName: u.Hostname(), MinVersion: tls.VersionTLS12}}
	if t.proxy != nil {
		if t.proxy.Scheme == "http" || t.proxy.Scheme == "https" {
			tr.DialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
				return t.proxyTunnel(ctx, network, addr)
			}
		} else {
			tr.Proxy = http.ProxyURL(t.proxy)
		}
	}
	resp, err := tr.RoundTrip(cloned)
	if err != nil {
		return nil, fmt.Errorf("download connection failed")
	}
	resp.Request = req
	return resp, nil
}

type bufferedConn struct {
	net.Conn
	reader *bufio.Reader
}

func (c *bufferedConn) Read(p []byte) (int, error) { return c.reader.Read(p) }

// CONNECT is used for HTTP as well as HTTPS. Go's ordinary HTTP-proxy path
// substitutes Request.Host into the absolute URL, which would undo IP pinning.
func (t *publicTransport) proxyTunnel(ctx context.Context, network, target string) (net.Conn, error) {
	p := t.proxy
	port := p.Port()
	if port == "" {
		if p.Scheme == "https" {
			port = "443"
		} else {
			port = "80"
		}
	}
	conn, err := t.dial(ctx, network, net.JoinHostPort(p.Hostname(), port))
	if err != nil {
		return nil, err
	}
	ok := false
	defer func() {
		if !ok {
			conn.Close()
		}
	}()
	rawConn := conn
	stop := context.AfterFunc(ctx, func() { rawConn.Close() })
	defer stop()
	if p.Scheme == "https" {
		secure := tls.Client(conn, &tls.Config{ServerName: p.Hostname(), MinVersion: tls.VersionTLS12})
		if err = secure.HandshakeContext(ctx); err != nil {
			return nil, err
		}
		conn = secure
	}
	r := &http.Request{Method: http.MethodConnect, URL: &url.URL{Opaque: target}, Host: target, Header: make(http.Header)}
	if p.User != nil {
		password, _ := p.User.Password()
		r.Header.Set("Proxy-Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(p.User.Username()+":"+password)))
	}
	if err = r.Write(conn); err != nil {
		return nil, err
	}
	reader := bufio.NewReader(conn)
	response, err := http.ReadResponse(reader, r)
	if err != nil {
		return nil, err
	}
	if response.StatusCode != 200 {
		response.Body.Close()
		return nil, errors.New("proxy CONNECT refused")
	}
	ok = true
	return &bufferedConn{Conn: conn, reader: reader}, nil
}
