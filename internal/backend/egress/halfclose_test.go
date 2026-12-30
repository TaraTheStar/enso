// SPDX-License-Identifier: AGPL-3.0-or-later

package egress_test

import (
	"bufio"
	"context"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/url"
	"testing"
	"time"

	"github.com/TaraTheStar/enso/v2/internal/backend/egress"
)

// TestProxyHalfClosedClient covers a client that shuts down its write side
// once the request is sent and then waits for the response, as BusyBox wget
// does for https URLs. net/http cancels the request context on that EOF, so
// a forward tied to it fails although the client is still reading.
func TestProxyHalfClosedClient(t *testing.T) {
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		time.Sleep(200 * time.Millisecond) // let the proxy see the EOF first
		_, _ = io.WriteString(w, "ok")
	}))
	defer upstream.Close()

	p := egress.New()
	if err := p.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer p.Close()
	u, _ := url.Parse(upstream.URL)
	p.Allow(u.Host)

	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, "GET "+upstream.URL+"/ HTTP/1.1\r\nHost: "+u.Host+"\r\nConnection: close\r\n\r\n")
	if err := c.(*net.TCPConn).CloseWrite(); err != nil {
		t.Fatalf("half-close: %v", err)
	}

	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK || string(body) != "ok" {
		t.Fatalf("half-closed client got %d %q, want 200 \"ok\"", resp.StatusCode, body)
	}
}

// TestProxyGatesHTTPSOnPort443 covers an https URL sent in absolute form
// (no CONNECT): the gate must judge port 443, which is what gets dialed.
func TestProxyGatesHTTPSOnPort443(t *testing.T) {
	p := egress.New()
	d := &recordingDecider{}
	p.SetDecider(d)
	if err := p.Start(); err != nil {
		t.Fatalf("start: %v", err)
	}
	defer p.Close()

	c, err := net.Dial("tcp", p.Addr())
	if err != nil {
		t.Fatalf("dial proxy: %v", err)
	}
	defer c.Close()
	_ = c.SetDeadline(time.Now().Add(5 * time.Second))
	_, _ = io.WriteString(c, "GET https://example.com/ HTTP/1.1\r\nHost: example.com\r\nConnection: close\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(c), nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden || d.target != "example.com:443" {
		t.Fatalf("got %d for %q, want 403 for example.com:443", resp.StatusCode, d.target)
	}
}

// recordingDecider refuses everything and remembers what it was asked.
type recordingDecider struct{ target string }

func (d *recordingDecider) AuthorizeEgress(_ context.Context, target string) bool {
	d.target = target
	return false
}
