package providertest

import (
	"errors"
	"net/http"
	"net/http/httptest"
)

// LocalClient is an explicitly injected transport that can only reach its fixture.
func LocalClient(server *httptest.Server) *http.Client {
	client := *server.Client()
	base := client.Transport
	client.Transport = localTransport{origin: server.URL, base: base}
	return &client
}

type localTransport struct {
	origin string
	base   http.RoundTripper
}

func (t localTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	if req.URL.Scheme+"://"+req.URL.Host != t.origin {
		if req.Body != nil {
			_ = req.Body.Close()
		}
		return nil, errors.New("request left its HTTP fixture")
	}
	return t.base.RoundTrip(req)
}
