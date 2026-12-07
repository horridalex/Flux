package main

import (
	"bufio"
	"io"
	"net"
	"net/http"
	"net/netip"
	"strings"
	"time"
)

// An HTTP proxy on the hotspot address, beside WireGuard. iOS and iPadOS send some of Apple's own
// traffic (iCloud Photos among it) around a VPN, so a device's WireGuard tunnel doesn't carry it
// and it leaves the iPhone as hotspot traffic. A device whose Wi-Fi proxy is set to this one sends
// its web traffic here instead, tunnel or not, and the iPhone makes the connections itself, like
// the rest of Flux's.
//
// It takes CONNECT, which is how HTTPS goes through a proxy, and plain HTTP requests. It only
// listens on the hotspot address, so only devices on the hotspot reach it.

// proxyPort is where the proxy listens. Tests set 0 for any free port.
var proxyPort = 8080

// proxyHeaderTimeout bounds how long a client may take to send its request line and headers.
const proxyHeaderTimeout = 30 * time.Second

// startProxy listens and serves until the listener closes. A port already in use leaves Flux
// without the proxy, not without WireGuard.
func (s *Server) startProxy(host netip.Addr) {
	l, err := net.Listen("tcp", netip.AddrPortFrom(host, uint16(proxyPort)).String())
	if err != nil {
		s.notice("proxy: %v", err)
		return
	}
	s.proxy = l
	s.stopped.Add(1)
	go func() {
		defer s.stopped.Done()
		for {
			c, err := l.Accept()
			if err != nil {
				return // closed by Close
			}
			go s.serveProxy(c)
		}
	}()
}

func (s *Server) serveProxy(client net.Conn) {
	keepAlive(client)
	untrack, ok := s.trackProxy(client)
	if !ok {
		client.Close()
		return
	}
	defer untrack()
	defer client.Close()
	client.SetReadDeadline(time.Now().Add(proxyHeaderTimeout))
	r := bufio.NewReader(client)
	req, err := http.ReadRequest(r)
	if err != nil {
		return
	}
	client.SetReadDeadline(time.Time{})
	target := req.Host
	if req.Method != http.MethodConnect {
		if req.URL.Host != "" {
			target = req.URL.Host
		}
		if _, _, err := net.SplitHostPort(target); err != nil {
			target = net.JoinHostPort(strings.Trim(target, "[]"), "80")
		}
	}
	out, err := s.dial("tcp", target)
	if err != nil {
		io.WriteString(client, "HTTP/1.1 502 Bad Gateway\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	defer out.Close()
	// Only the internet: not the iPhone itself, which would loop back into this proxy, nor the
	// tunnel's own addresses.
	if a, ok := out.RemoteAddr().(*net.TCPAddr); !ok || s.proxyRefuses(a) {
		io.WriteString(client, "HTTP/1.1 403 Forbidden\r\nContent-Length: 0\r\nConnection: close\r\n\r\n")
		return
	}
	keepAlive(out)
	untrackOut, _ := s.trackProxy(out)
	defer untrackOut()
	if req.Method == http.MethodConnect {
		if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
			return
		}
	} else {
		// The request goes on in origin form, without the headers meant for the proxy.
		req.Header.Del("Proxy-Connection")
		req.Header.Del("Proxy-Authorization")
		if err := req.Write(countingWriter{out, s, true}); err != nil {
			return
		}
	}
	done := make(chan struct{}, 2)
	go func() {
		s.copy(out, r, netip.Addr{}, true) // r holds anything the client sent after its headers
		if c, ok := out.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		}
		done <- struct{}{}
	}()
	go func() {
		s.copy(client, out, netip.Addr{}, false)
		if c, ok := client.(interface{ CloseWrite() error }); ok {
			c.CloseWrite()
		}
		done <- struct{}{}
	}()
	<-done
	<-done
}

// proxyRefuses says whether the proxy may not connect to a. The iPhone's own hotspot address is
// out, since its proxy port would loop back here. Tests, whose hosts are all on loopback, are kept
// only from the proxy itself.
func (s *Server) proxyRefuses(a *net.TCPAddr) bool {
	to := netip.AddrPortFrom(a.AddrPort().Addr().Unmap(), a.AddrPort().Port())
	if s.proxyLoopback && to.Addr().IsLoopback() {
		self, _ := netip.ParseAddrPort(s.proxy.Addr().String())
		return to == self
	}
	return to.Addr() == s.proxyHost || !forwardable(to.Addr())
}

// keepAlive probes a quiet connection rarely, like the tunnel's: a device that leaves the hotspot
// never closes its connections.
func keepAlive(c net.Conn) {
	if t, ok := c.(*net.TCPConn); ok {
		t.SetKeepAliveConfig(net.KeepAliveConfig{Enable: true, Idle: 10 * time.Minute, Interval: 30 * time.Second, Count: 4})
	}
}

// trackProxy keeps an open proxy connection, so Close can end it. False once the server is closing.
func (s *Server) trackProxy(c net.Conn) (untrack func(), ok bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.closing {
		return func() {}, false
	}
	s.proxied[c] = struct{}{}
	return func() {
		s.mu.Lock()
		delete(s.proxied, c)
		s.mu.Unlock()
	}, true
}

// countingWriter counts what goes through it as the proxy's traffic.
type countingWriter struct {
	w  io.Writer
	s  *Server
	up bool
}

func (c countingWriter) Write(p []byte) (int, error) {
	n, err := c.w.Write(p)
	c.s.count(netip.Addr{}, c.up, n)
	return n, err
}
