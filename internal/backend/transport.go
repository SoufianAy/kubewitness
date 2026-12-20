package backend

import (
	"crypto/tls"
	"crypto/x509"
	"encoding/base64"
	"fmt"
	"net/http"
	"os"
	"strings"
)

// Auth is how a backend client authenticates: a bearer token file read on
// every request (so rotated tokens work), a CA file and fixed headers.
type Auth struct {
	Name            string // backend name for error messages
	BearerTokenFile string
	// Scheme of the Authorization header for the token file: Bearer
	// (default), ApiKey, or Basic, where the file holds user:password.
	Scheme  string
	CAFile  string
	Headers map[string]string
}

// Transport returns the HTTP transport for a backend with this
// authentication. Wrap it in a Guard before use.
func (a Auth) Transport() (http.RoundTripper, error) {
	base := http.DefaultTransport.(*http.Transport).Clone()
	if a.CAFile != "" {
		pem, err := os.ReadFile(a.CAFile)
		if err != nil {
			return nil, fmt.Errorf("%s CA file: %w", a.Name, err)
		}
		pool, err := x509.SystemCertPool()
		if err != nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(pem) {
			return nil, fmt.Errorf("%s CA file %s holds no PEM certificate", a.Name, a.CAFile)
		}
		base.TLSClientConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	return &authTransport{next: base, auth: a}, nil
}

type authTransport struct {
	next http.RoundTripper
	auth Auth
}

func (t *authTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	req = req.Clone(req.Context())
	for k, v := range t.auth.Headers {
		req.Header.Set(k, v)
	}
	if t.auth.BearerTokenFile != "" {
		b, err := os.ReadFile(t.auth.BearerTokenFile)
		if err != nil {
			return nil, fmt.Errorf("%s bearer token: %w", t.auth.Name, err)
		}
		token := strings.TrimSpace(string(b))
		switch t.auth.Scheme {
		case "", "Bearer":
			req.Header.Set("Authorization", "Bearer "+token)
		case "Basic":
			req.Header.Set("Authorization", "Basic "+base64.StdEncoding.EncodeToString([]byte(token)))
		default:
			req.Header.Set("Authorization", t.auth.Scheme+" "+token)
		}
	}
	return t.next.RoundTrip(req)
}
