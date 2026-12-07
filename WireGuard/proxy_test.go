package main

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"net/http"
	"strings"
	"testing"
	"time"
)

func init() { proxyPort = 0 } // any free port, so tests never collide on 8080

// proxySetup is setup with the proxy allowed to reach the test listeners on loopback.
func proxySetup(t *testing.T) (*Server, string) {
	s, _ := setup(t)
	if s.proxy == nil {
		t.Fatal("no proxy listening")
	}
	s.proxyLoopback = true
	return s, s.proxy.Addr().String()
}

func dialProxy(t *testing.T, proxy string) net.Conn {
	c, err := net.Dial("tcp", proxy)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { c.Close() })
	c.SetDeadline(time.Now().Add(15 * time.Second))
	return c
}

func TestProxyConnectReachesTheHostAndCounts(t *testing.T) {
	s, proxy := proxySetup(t)
	target := tcpServer(t, 1000)
	c := dialProxy(t, proxy)
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	r := bufio.NewReader(c)
	resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect})
	if err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	c.Write([]byte("hello"))
	n, err := io.Copy(io.Discard, r)
	if err != nil || n != 1000 {
		t.Fatalf("got %d bytes, %v", n, err)
	}
	st := s.Stats()
	if st.Up != 5 || st.Down != 1000 {
		t.Fatalf("counted up %d down %d, want 5 and 1000", st.Up, st.Down)
	}
	if len(st.Devices) != 0 {
		t.Fatalf("devices %v, want none: the proxy's traffic is no device's", st.Devices)
	}
}

func TestProxyForwardsPlainHTTP(t *testing.T) {
	_, proxy := proxySetup(t)
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { l.Close() })
	go http.Serve(l, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Proxy-Connection") != "" || strings.HasPrefix(r.RequestURI, "http") {
			http.Error(w, "proxy headers or an absolute URI reached the host", 400)
			return
		}
		io.WriteString(w, "photo")
	}))
	target := viaRemote(l.Addr().String())
	c := dialProxy(t, proxy)
	fmt.Fprintf(c, "GET http://%s/p HTTP/1.1\r\nHost: %s\r\nProxy-Connection: keep-alive\r\nConnection: close\r\n\r\n", target, target)
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != 200 || string(body) != "photo" {
		t.Fatalf("got %d %q", resp.StatusCode, body)
	}
}

// A request to the proxy's own address would loop back into it, one connection after another.
func TestProxyRefusesItsOwnAddress(t *testing.T) {
	_, proxy := proxySetup(t)
	c := dialProxy(t, proxy)
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", proxy, proxy)
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 403 {
		t.Fatalf("got %d, want 403", resp.StatusCode)
	}
}

func TestProxyAnswersBadGatewayWhenTheHostIsDown(t *testing.T) {
	_, proxy := proxySetup(t)
	l, _ := net.Listen("tcp", "127.0.0.1:0")
	closed := viaRemote(l.Addr().String())
	l.Close()
	c := dialProxy(t, proxy)
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", closed, closed)
	resp, err := http.ReadResponse(bufio.NewReader(c), &http.Request{Method: http.MethodConnect})
	if err != nil {
		t.Fatal(err)
	}
	if resp.StatusCode != 502 {
		t.Fatalf("got %d, want 502", resp.StatusCode)
	}
}

// Stopping Flux ends the proxy's open connections and its listener.
func TestCloseEndsTheProxy(t *testing.T) {
	s, proxy := proxySetup(t)
	target := tcpServer(t, 0) // waits for 5 bytes that never come
	c := dialProxy(t, proxy)
	fmt.Fprintf(c, "CONNECT %s HTTP/1.1\r\nHost: %s\r\n\r\n", target, target)
	r := bufio.NewReader(c)
	if resp, err := http.ReadResponse(r, &http.Request{Method: http.MethodConnect}); err != nil || resp.StatusCode != 200 {
		t.Fatalf("CONNECT: %v %v", resp, err)
	}
	done := make(chan struct{})
	go func() { s.Close(); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("Close waited on an open proxy connection")
	}
	if _, err := r.ReadByte(); err == nil {
		t.Fatal("the proxied connection is still open")
	}
	if _, err := net.DialTimeout("tcp", proxy, time.Second); err == nil {
		t.Fatal("the proxy still listens")
	}
}
