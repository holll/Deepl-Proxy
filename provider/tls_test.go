package provider

import (
	"crypto/tls"
	"crypto/x509"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httptrace"
	"sync/atomic"
	"testing"
)

func TestDeepLReusesTLSConnectionAcrossKeys(t *testing.T) {
	for _, tc := range []struct {
		proto string
		h2    bool
	}{
		{proto: "HTTP/1.1"},
		{proto: "HTTP/2.0", h2: true},
	} {
		t.Run(tc.proto, func(t *testing.T) {
			const form = "text=hello&target_lang=ZH"
			var calls atomic.Int64
			srv := httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				i := calls.Add(1) - 1
				if got, want := r.Header.Get("Authorization"), fmt.Sprintf("DeepL-Auth-Key key-%d", i%2); got != want {
					t.Errorf("authorization = %q, want %q", got, want)
				}
				if body, err := io.ReadAll(r.Body); err != nil || string(body) != form {
					t.Errorf("body = %q, error = %v", body, err)
				}
				if r.Proto != tc.proto || r.URL.Path != "/v2/translate" || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/x-www-form-urlencoded" {
					t.Errorf("unexpected request: %s %s %s %q", r.Method, r.URL.Path, r.Proto, r.Header.Get("Content-Type"))
				}
				_, _ = io.WriteString(w, `{"translations":[{"text":"你好"}]}`)
			}))
			srv.EnableHTTP2 = tc.h2
			srv.StartTLS()
			t.Cleanup(srv.Close)

			// Use the actual production pool settings, trust only the test server's
			// certificate, and never disable verification. These tests aren't parallel.
			previous := httpClient
			transport := previous.Transport.(*http.Transport).Clone()
			roots := x509.NewCertPool()
			roots.AddCert(srv.Certificate())
			transport.TLSClientConfig = &tls.Config{RootCAs: roots}
			httpClient = &http.Client{Timeout: previous.Timeout, Transport: transport}
			t.Cleanup(func() {
				httpClient = previous
				transport.CloseIdleConnections()
			})

			const n = 10
			var handshakes, reused atomic.Int64
			trace := &httptrace.ClientTrace{
				TLSHandshakeDone: func(_ tls.ConnectionState, err error) {
					if err == nil {
						handshakes.Add(1)
					}
				},
				GotConn: func(info httptrace.GotConnInfo) {
					if info.Reused {
						reused.Add(1)
					}
				},
			}
			ctx := httptrace.WithClientTrace(t.Context(), trace)
			for i := range n {
				res, err := (DeepL{}).Translate(ctx, srv.URL, fmt.Sprintf("key-%d", i%2), &TranslateRequest{FormParams: form})
				if err != nil || res.StatusCode != http.StatusOK {
					t.Fatalf("translate #%d: response=%+v, error=%v", i, res, err)
				}
			}
			if got := calls.Load(); got != n {
				t.Fatalf("upstream calls = %d, want %d", got, n)
			}
			if got := handshakes.Load(); got != 1 {
				t.Errorf("TLS handshakes = %d, want 1", got)
			}
			if got := reused.Load(); got != n-1 {
				t.Errorf("reused connections = %d, want %d", got, n-1)
			}
		})
	}
}
