package outboundproxy_test

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/machineroots"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/nodeidentity/testpki"
	"github.com/onprem-ai/platform/planes/inference/lifecycle-manager/internal/outboundproxy"
)

// serverSignedByAFolderAuthority is an HTTPS server whose certificate is
// issued by a certificate authority that sits in a trusted certificate
// authorities folder, and that folder's roots.
func serverSignedByAFolderAuthority(t *testing.T) (*httptest.Server, *x509.CertPool) {
	t.Helper()
	root, err := testpki.NewAuthority("___probe___ inspecting proxy authority")
	if err != nil {
		t.Fatal(err)
	}
	certificate, err := root.ServerCertificate("localhost", proxiedHost, "127.0.0.1")
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(writer, "model bytes")
	}))
	server.TLS = root.ServerTLSConfig(certificate, false)
	server.StartTLS()
	t.Cleanup(server.Close)

	folder := filepath.Join(t.TempDir(), "trusted-certificate-authorities")
	if err := os.Mkdir(folder, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(folder, "proxy.pem"), []byte(root.PEM), 0o644); err != nil {
		t.Fatal(err)
	}
	roots := machineroots.Read(folder)
	if len(roots.Folder.Certificates()) != 1 || len(roots.Folder.Refusals()) != 0 {
		t.Fatalf("the folder was read as %+v", roots.Folder)
	}
	return server, roots.Pool
}

func get(client *http.Client, target string) (string, error) {
	request, err := http.NewRequestWithContext(context.Background(), http.MethodGet, target, nil)
	if err != nil {
		return "", err
	}
	response, err := client.Do(request)
	if err != nil {
		return "", err
	}
	defer func() { _ = response.Body.Close() }()
	body, err := io.ReadAll(response.Body)
	return string(body), err
}

func TestAnHTTPClientTrustsTheFoldersCertificateAuthority(t *testing.T) {
	server, folderRoots := serverSignedByAFolderAuthority(t)
	cases := map[string]struct {
		proxy  func(t *testing.T) *outboundproxy.Proxy
		target string
	}{
		"direct": {
			proxy:  func(t *testing.T) *outboundproxy.Proxy { return newProxy(t, "", "") },
			target: server.URL,
		},
		"through the proxy": {
			proxy: func(t *testing.T) *outboundproxy.Proxy {
				return newProxy(t, startProxy(t).URL("", ""), "")
			},
			target: "https://" + proxiedAddress(t, server.Listener.Addr().String()),
		},
	}
	for name, test := range cases {
		t.Run(name, func(t *testing.T) {
			body, err := get(test.proxy(t).TrustingRoots(folderRoots).HTTPClient(0), test.target)
			if err != nil || body != "model bytes" {
				t.Fatalf("with the folder trusted: body %q, error %v", body, err)
			}

			_, err = get(test.proxy(t).HTTPClient(0), test.target)
			var unknown x509.UnknownAuthorityError
			if !errors.As(err, &unknown) {
				t.Fatalf("without the folder the server must be refused as an unknown authority, got %v", err)
			}
		})
	}
}

func TestConfigureTransportKeepsTheTransportsOwnTLSSettings(t *testing.T) {
	_, folderRoots := serverSignedByAFolderAuthority(t)
	transport := &http.Transport{}
	transport.TLSClientConfig = &tls.Config{ServerName: "example.com", MinVersion: tls.VersionTLS12}
	original := transport.TLSClientConfig
	newProxy(t, "", "").TrustingRoots(folderRoots).ConfigureTransport(transport)
	if transport.TLSClientConfig.RootCAs != folderRoots || transport.TLSClientConfig.ServerName != "example.com" {
		t.Fatalf("TLS settings = %+v", transport.TLSClientConfig)
	}
	if original.RootCAs != nil {
		t.Fatal("the caller's TLS settings were changed in place")
	}
}

func TestANilProxyTrustingRootsIsNoProxy(t *testing.T) {
	var proxy *outboundproxy.Proxy
	trusting := proxy.TrustingRoots(x509.NewCertPool())
	if trusting.InUse() {
		t.Fatal("a nil proxy trusting roots must still be no proxy")
	}
}
