package proxydial

import (
	"bufio"
	"context"
	"encoding/base64"
	"io"
	"net"
	"net/http"
	"net/url"
	"testing"
	"time"
)

// TestRelayAuthenticatedUpstream 验证中转经带账号密码的 CONNECT 上游转发域名目标，凭据错误时返回 SOCKS5 失败
func TestRelayAuthenticatedUpstream(t *testing.T) {
	echo, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer echo.Close()
	go func() {
		for {
			conn, err := echo.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				_, _ = io.Copy(conn, conn)
			}()
		}
	}()
	upstream, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer upstream.Close()
	targets := make(chan string, 4)
	expected := "Basic " + base64.StdEncoding.EncodeToString([]byte("user:secret"))
	go func() {
		for {
			conn, err := upstream.Accept()
			if err != nil {
				return
			}
			go func() {
				defer conn.Close()
				request, err := http.ReadRequest(bufio.NewReader(conn))
				if err != nil {
					return
				}
				if request.Header.Get("Proxy-Authorization") != expected {
					_, _ = conn.Write([]byte("HTTP/1.1 407 Proxy Authentication Required\r\n\r\n"))
					return
				}
				targets <- request.Host
				target, err := net.Dial("tcp", echo.Addr().String())
				if err != nil {
					return
				}
				defer target.Close()
				_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
				go func() { _, _ = io.Copy(target, conn) }()
				_, _ = io.Copy(conn, target)
			}()
		}
	}()

	for _, password := range []string{"secret", "wrong"} {
		relay, err := StartRelay(&url.URL{Scheme: "http", User: url.UserPassword("user", password), Host: upstream.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		scheme := "socks5"
		if password == "secret" {
			scheme = "socks5h"
		}
		client, err := Dialer(&url.URL{Scheme: scheme, Host: relay.Addr().String()})
		if err != nil {
			t.Fatal(err)
		}
		conn, err := client.DialContext(context.Background(), "tcp", "aistudio.google.com:443")
		if password == "wrong" {
			if err == nil {
				_ = conn.Close()
				t.Fatal("错误凭据仍建立了连接")
			}
			_ = relay.Close()
			continue
		}
		if err != nil {
			t.Fatal(err)
		}
		if target := <-targets; target != "aistudio.google.com:443" {
			t.Fatalf("上游收到目标 %q", target)
		}
		_ = conn.SetDeadline(time.Now().Add(5 * time.Second))
		if _, err := conn.Write([]byte("ping")); err != nil {
			t.Fatal(err)
		}
		reply := make([]byte, 4)
		if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "ping" {
			t.Fatalf("回显 %q, err = %v", reply, err)
		}
		_ = conn.Close()
		_ = relay.Close()
	}
}

// TestConnectDialerPreservesCoalescedTunnelBytes 验证代理将 200 响应与上游首包数据合包发送时，bufio.Reader 预读的尾随字节不会丢失
func TestConnectDialerPreservesCoalescedTunnelBytes(t *testing.T) {
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyListener.Close()

	const expectedBanner = "SSH-2.0-coalesced-banner\r\n"
	go func() {
		conn, acceptErr := proxyListener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		_, readErr := http.ReadRequest(bufio.NewReader(conn))
		if readErr != nil {
			return
		}
		// 单次 Write 将 CONNECT 200 响应头与上游首个数据包合包发回
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n" + expectedBanner))
		buf := make([]byte, 4)
		if _, err := io.ReadFull(conn, buf); err == nil {
			_, _ = conn.Write(buf)
		}
	}()

	d, err := Dialer(&url.URL{Scheme: "http", Host: proxyListener.Addr().String()})
	if err != nil {
		t.Fatal(err)
	}
	conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(5 * time.Second))

	banner := make([]byte, len(expectedBanner))
	if _, err := io.ReadFull(conn, banner); err != nil {
		t.Fatalf("reading coalesced tunnel bytes failed: %v", err)
	}
	if string(banner) != expectedBanner {
		t.Fatalf("coalesced bytes corrupted: got %q, want %q", string(banner), expectedBanner)
	}
	if _, err := conn.Write([]byte("pong")); err != nil {
		t.Fatal(err)
	}
	reply := make([]byte, 4)
	if _, err := io.ReadFull(conn, reply); err != nil || string(reply) != "pong" {
		t.Fatalf("follow-up echo got %q, err=%v", string(reply), err)
	}
}

func TestConnectDialerPasswordOnlyAuth(t *testing.T) {
	proxyListener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer proxyListener.Close()

	gotAuthCh := make(chan string, 1)
	go func() {
		conn, acceptErr := proxyListener.Accept()
		if acceptErr != nil {
			return
		}
		defer conn.Close()
		req, readErr := http.ReadRequest(bufio.NewReader(conn))
		if readErr != nil {
			return
		}
		gotAuthCh <- req.Header.Get("Proxy-Authorization")
		_, _ = conn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))
	}()

	proxyURL, err := url.Parse("http://:secret-token@" + proxyListener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	d, err := Dialer(proxyURL)
	if err != nil {
		t.Fatal(err)
	}
	conn, err := d.DialContext(context.Background(), "tcp", "example.com:443")
	if err != nil {
		t.Fatalf("DialContext password-only auth failed: %v", err)
	}
	_ = conn.Close()

	wantAuth := "Basic " + base64.StdEncoding.EncodeToString([]byte(":secret-token"))
	if got := <-gotAuthCh; got != wantAuth {
		t.Fatalf("Proxy-Authorization = %q, want %q", got, wantAuth)
	}
}

