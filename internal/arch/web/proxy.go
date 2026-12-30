package web

import (
	"io"
	"net"
	"net/http"
	"net/http/httputil"
)

// proxy is the browser's only way to the internet: scripts of a page can ask for any address, so every connection
// goes through the same public-only dialer as our own requests.
type proxy struct {
	dialer  *net.Dialer
	forward *httputil.ReverseProxy
}

func newProxy(allowPrivate bool) *proxy {
	return &proxy{
		dialer: newDialer(allowPrivate),
		forward: &httputil.ReverseProxy{
			Rewrite:      func(*httputil.ProxyRequest) {}, // the URL is already absolute
			Transport:    newTransport(allowPrivate),
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) { w.WriteHeader(http.StatusBadGateway) },
		},
	}
}

func (p *proxy) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	switch {
	case r.Method == http.MethodConnect:
		p.tunnel(w, r)
	case r.URL.IsAbs():
		p.forward.ServeHTTP(w, r)
	default:
		w.WriteHeader(http.StatusBadRequest)
	}
}

// tunnel connects an https page: the bytes pass as they are.
func (p *proxy) tunnel(w http.ResponseWriter, r *http.Request) {
	target, err := p.dialer.DialContext(r.Context(), "tcp", r.Host)
	if err != nil {
		w.WriteHeader(http.StatusBadGateway)
		return
	}
	defer target.Close()
	client, buffered, err := http.NewResponseController(w).Hijack()
	if err != nil {
		return
	}
	defer client.Close()
	if _, err := io.WriteString(client, "HTTP/1.1 200 Connection Established\r\n\r\n"); err != nil {
		return
	}

	// Either side closing ends both copies
	done := make(chan struct{}, 2)
	go func() { io.Copy(target, buffered); done <- struct{}{} }()
	go func() { io.Copy(client, target); done <- struct{}{} }()
	<-done
}
