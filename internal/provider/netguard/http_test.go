package netguard

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"reflect"
	"testing"
	"time"
)

func TestSafeHandoff(t *testing.T) {
	for _, raw := range []string{
		"https://media.test/a.m3u8?sig=x%2Fy",
		"https://1.1.1.1/video",
		"https://[2606:4700::1111]/video",
	} {
		if !SafeHandoff(raw) {
			t.Errorf("rejected %s", raw)
		}
	}
	for _, raw := range []string{
		"file:///video", "https://user@media.test/video", "https://media.test\\video",
		"http://localhost./", "http://media.local/", "http://home.arpa/",
		"http://127.0.0.1/", "http://10.1.0.1/", "http://169.254.1.1/", "http://100.64.1.1/",
		"http://[::1]/", "http://[::ffff:192.168.1.1]/", "http://[fd00::1]/", "http://[fe80::1]/",
		"http://[64:ff9b::7f00:1]/", "http://[2002:7f00:1::]/",
		"http://[ff02::1]/", "http://240.0.0.1/", "http://192.0.2.1/",
		"http://127.1/", "http://0x7f.0x01/", "http://127.０.０.１/",
	} {
		if SafeHandoff(raw) {
			t.Errorf("accepted %s", raw)
		}
	}
}

func TestPublicDialPinsAddressesAndChecksEachResolution(t *testing.T) {
	public := netip.MustParseAddr("1.1.1.1")
	another := netip.MustParseAddr("2606:4700::1111")
	private := netip.MustParseAddr("::ffff:127.0.0.1")
	var lookups int
	var dialed []string
	unreachable := errors.New("fixture address unreachable")
	connect := publicDial(func(_ context.Context, network, host string) ([]netip.Addr, error) {
		if network != "ip" || host != "media.test" {
			t.Fatalf("unexpected lookup: %s %s", network, host)
		}
		lookups++
		if lookups == 1 {
			return []netip.Addr{public, another}, nil
		}
		return []netip.Addr{public, private}, nil
	}, func(_ context.Context, _, addr string) (net.Conn, error) {
		dialed = append(dialed, addr)
		return nil, unreachable
	})
	if _, err := connect(t.Context(), "tcp", "media.test:443"); !errors.Is(err, unreachable) {
		t.Fatalf("initial dial error = %v", err)
	}
	if _, err := connect(t.Context(), "tcp", "media.test:443"); !errors.Is(err, ErrDestination) {
		t.Fatalf("changed DNS dial error = %v", err)
	}
	want := []string{"1.1.1.1:443", "[2606:4700::1111]:443"}
	if lookups != 2 || !reflect.DeepEqual(dialed, want) {
		t.Fatalf("lookups=%d dials=%v, want 2 and %v", lookups, dialed, want)
	}
}

func TestClientGuardsRedirectsAndDisablesProxy(t *testing.T) {
	failure := errors.New("original proxy or dial hook must not run")
	base := &http.Transport{
		Proxy:          func(*http.Request) (*url.URL, error) { return nil, failure },
		DialTLSContext: func(context.Context, string, string) (net.Conn, error) { return nil, failure },
	}
	client := NewClient(&http.Client{Transport: base, Timeout: time.Second})
	defer client.CloseIdleConnections()
	guarded := client.Transport.(transport).base.(*http.Transport)
	if guarded.Proxy != nil || guarded.DialTLSContext != nil || guarded.DialContext == nil || base.Proxy == nil {
		t.Fatal("guard did not replace the transport's routing hooks")
	}
	var hosts []string
	guarded.DialContext = publicDial(func(_ context.Context, _, host string) ([]netip.Addr, error) {
		hosts = append(hosts, host)
		return []netip.Addr{netip.MustParseAddr("1.1.1.1")}, nil
	}, func(_ context.Context, _, addr string) (net.Conn, error) {
		if addr != "1.1.1.1:80" {
			return nil, errors.New("unexpected numeric address")
		}
		clientConn, serverConn := net.Pipe()
		go func() {
			defer serverConn.Close()
			req, err := http.ReadRequest(bufio.NewReader(serverConn))
			if err != nil {
				return
			}
			switch req.Host {
			case "catalogue.test":
				_, _ = io.WriteString(serverConn, "HTTP/1.1 302 Found\r\nLocation: http://media.test/video\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
			case "media.test":
				_, _ = io.WriteString(serverConn, "HTTP/1.1 302 Found\r\nLocation: http://192.168.0.1/video\r\nConnection: close\r\nContent-Length: 0\r\n\r\n")
			}
		}()
		return clientConn, nil
	})
	if _, err := client.Get("http://catalogue.test"); !errors.Is(err, ErrDestination) {
		t.Fatalf("redirect error = %v", err)
	}
	if want := []string{"catalogue.test", "media.test"}; !reflect.DeepEqual(hosts, want) {
		t.Fatalf("lookup hosts %v, want %v", hosts, want)
	}
}
