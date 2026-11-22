// Package netguard restricts native provider connections to public HTTP(S).
package netguard

import (
	"context"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
	"time"
)

var ErrDestination = errors.New("provider destination is not public HTTP(S)")

// NewClient copies the HTTP client and guards standard HTTP(S) connections,
// including redirects from configured endpoints. Explicitly injected custom
// RoundTrippers and TLSNextProto handlers are trusted code; any connections
// they open independently are subject to their own policy.
func NewClient(client *http.Client) *http.Client {
	if client == nil {
		client = http.DefaultClient
	}
	copy := *client
	if _, guarded := copy.Transport.(transport); guarded {
		return &copy
	}
	base := copy.Transport
	if base == nil {
		base = http.DefaultTransport
	}
	standard, ok := base.(*http.Transport)
	if ok {
		direct := standard.Clone()
		direct.Proxy = nil // A proxy could resolve the name and bypass the guarded dial.
		direct.DialTLS = nil
		direct.DialTLSContext = nil
		direct.DialContext = publicDial(net.DefaultResolver.LookupNetIP, (&net.Dialer{KeepAlive: 30 * time.Second}).DialContext)
		base = direct
	}
	copy.Transport = transport{base: base, public: ok}
	return &copy
}

type transport struct {
	base   http.RoundTripper
	public bool
}

type dialDeadlineKey struct{}

func (t transport) RoundTrip(req *http.Request) (*http.Response, error) {
	if !httpURL(req.URL) || (t.public && !publicHost(req.URL.Hostname())) {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, ErrDestination
	}
	if deadline, ok := req.Context().Deadline(); t.public && ok {
		// net/http detaches connection dials from the request but preserves context values.
		req = req.WithContext(context.WithValue(req.Context(), dialDeadlineKey{}, deadline))
	}
	return t.base.RoundTrip(req)
}

func (t transport) CloseIdleConnections() {
	if closer, ok := t.base.(interface{ CloseIdleConnections() }); ok {
		closer.CloseIdleConnections()
	}
}

func httpURL(u *url.URL) bool {
	return (u.Scheme == "http" || u.Scheme == "https") && u.Hostname() != "" &&
		u.User == nil && u.Opaque == "" && !strings.ContainsAny(u.String(), "\\ \t\r\n")
}

// SafeHandoff screens URLs handed to mpv, which resolves its own DNS and
// follows redirects and nested playlists independently of this transport.
func SafeHandoff(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && httpURL(u) && publicHost(u.Hostname())
}

func publicHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	if ip, err := netip.ParseAddr(host); err == nil {
		return publicIP(ip)
	}
	i := strings.LastIndexByte(host, '.')
	last := host[i+1:]
	for _, c := range host {
		if !(c >= 'a' && c <= 'z' || c >= '0' && c <= '9' || c == '.' || c == '-') {
			return false
		}
	}
	// Numeric shorthand can be interpreted as an IP by other clients.
	numeric := strings.Trim(last, "0123456789") == ""
	return i >= 0 && !numeric && !strings.HasPrefix(last, "0x") &&
		last != "localhost" && last != "local" && host != "home.arpa" && !strings.HasSuffix(host, ".home.arpa")
}

func publicDial(
	lookup func(context.Context, string, string) ([]netip.Addr, error),
	dial func(context.Context, string, string) (net.Conn, error),
) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil {
			return nil, err
		}
		deadline := time.Now().Add(30 * time.Second)
		if requestDeadline, ok := ctx.Value(dialDeadlineKey{}).(time.Time); ok && requestDeadline.Before(deadline) {
			deadline = requestDeadline
		}
		ctx, cancel := context.WithDeadline(ctx, deadline)
		defer cancel()
		ips := []netip.Addr{}
		if ip, err := netip.ParseAddr(host); err == nil {
			ips = append(ips, ip)
		} else {
			ips, err = lookup(ctx, "ip", host)
			if err != nil {
				return nil, err
			}
		}
		if len(ips) == 0 {
			return nil, ErrDestination
		}
		for _, ip := range ips {
			if !publicIP(ip) {
				return nil, ErrDestination
			}
		}
		var last error
		deadline, _ = ctx.Deadline()
		for i, ip := range ips {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			// Leave a share of the remaining budget for each later address.
			now := time.Now()
			attempt, stop := context.WithDeadline(ctx, now.Add(deadline.Sub(now)/time.Duration(len(ips)-i)))
			// Dial the checked numeric address; HTTP Host and TLS SNI still use the URL.
			conn, err := dial(attempt, network, net.JoinHostPort(ip.Unmap().String(), port))
			stop()
			if err == nil {
				return conn, nil
			}
			last = err
		}
		return nil, last
	}
}

var ipv6Global = netip.MustParsePrefix("2000::/3")

// IsGlobalUnicast also accepts private and several special-purpose ranges.
var specialNetworks = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"),
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("192.0.2.0/24"),
	netip.MustParsePrefix("192.88.99.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"),
	netip.MustParsePrefix("198.51.100.0/24"),
	netip.MustParsePrefix("203.0.113.0/24"),
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("2001::/23"),
	netip.MustParsePrefix("2001:db8::/32"),
	netip.MustParsePrefix("2002::/16"),
	netip.MustParsePrefix("3fff::/20"),
}

func publicIP(ip netip.Addr) bool {
	if ip.Zone() != "" {
		return false
	}
	ip = ip.Unmap()
	if !ip.IsGlobalUnicast() || ip.IsPrivate() || (ip.Is6() && !ipv6Global.Contains(ip)) {
		return false
	}
	for _, prefix := range specialNetworks {
		if prefix.Contains(ip) {
			return false
		}
	}
	return true
}
