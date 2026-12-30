package main

import (
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"io"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
)

// writeTestHubTLS generates a self-signed certificate carrying the hub's DNS
// identity and writes ca.crt / server.crt / server.key into a temp dir,
// mirroring the hub-tls secret layout. It returns the cert dir, the PEM
// blocks, and an unstarted httptest server configured with that cert.
func writeTestHubTLS(t *testing.T) (certDir string, tlsSrv *httptest.Server) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatalf("gen key: %v", err)
	}
	tmpl := &x509.Certificate{
		SerialNumber:          big.NewInt(1),
		Subject:               pkix.Name{CommonName: rolloutForwardServerName},
		DNSNames:              []string{rolloutForwardServerName},
		NotBefore:             time.Now().Add(-time.Hour),
		NotAfter:              time.Now().Add(time.Hour),
		KeyUsage:              x509.KeyUsageKeyEncipherment | x509.KeyUsageDigitalSignature | x509.KeyUsageCertSign,
		ExtKeyUsage:           []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
		IsCA:                  true,
		BasicConstraintsValid: true,
	}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatalf("create cert: %v", err)
	}
	keyDER, _ := x509.MarshalECPrivateKey(key)
	certPEM := pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der})
	keyPEM := pem.EncodeToMemory(&pem.Block{Type: "EC PRIVATE KEY", Bytes: keyDER})

	dir := t.TempDir()
	for name, body := range map[string][]byte{"ca.crt": certPEM, "server.crt": certPEM, "server.key": keyPEM} {
		if err := os.WriteFile(filepath.Join(dir, name), body, 0o600); err != nil {
			t.Fatalf("write %s: %v", name, err)
		}
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		t.Fatalf("keypair: %v", err)
	}
	srv := httptest.NewUnstartedServer(nil)
	srv.TLS = &tls.Config{Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS12}
	return dir, srv
}

// newForwarderPinnedTo builds the production forwarder from certDir, then
// swaps only its DialContext so "master:port" reaches the test server. The
// TLS config (ServerName override + RootCAs) stays exactly what production
// builds — that is the property under test.
func newForwarderPinnedTo(t *testing.T, certDir string, port int, srv *httptest.Server) *podRolloutForwarder {
	t.Helper()
	f, err := newPodRolloutForwarder(hubCAFile(filepath.Join(certDir, "server.crt")), port)
	if err != nil {
		t.Fatalf("forwarder: %v", err)
	}
	tr := f.client.Transport.(*http.Transport).Clone()
	tr.DialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return net.Dial(network, srv.Listener.Addr().String())
	}
	f.client.Transport = tr
	return f
}

// hub#120c: the forwarder dials the master's PodIP (an IP the server cert
// has no SAN for) but verifies against ServerName=hub.sdp-workflow.svc.
// This is what lets pod-to-pod forwarding stay TLS-verified without
// InsecureSkipVerify, and the request body must arrive intact.
func TestPodRolloutForwarder_ServerNameOverrideVerifiesAndRelays(t *testing.T) {
	certDir, srv := writeTestHubTLS(t)
	var gotPath, gotBody string
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"ok":true}`))
	})
	srv.StartTLS()
	defer srv.Close()

	f := newForwarderPinnedTo(t, certDir, 9443, srv)
	runID := uuid.New()
	if err := f.ForwardRolloutControl(context.Background(), "10.244.0.7", runID, "canary", "promote", "alice"); err != nil {
		t.Fatalf("forward with ServerName override must verify: %v", err)
	}
	if gotPath != "/internal/rollout/control" {
		t.Fatalf("path %q", gotPath)
	}
	var decoded rolloutControlRequest
	if err := json.Unmarshal([]byte(gotBody), &decoded); err != nil || decoded.RunID != runID || decoded.TaskName != "canary" || decoded.Action != "promote" || decoded.Operator != "alice" {
		t.Fatalf("body not relayed intact: %s (%v)", gotBody, err)
	}
}

// hub#120c: the forwarder refuses a peer whose certificate does not chain to
// the hub CA — the ServerName override must not weaken verification.
func TestPodRolloutForwarder_RejectsForeignCA(t *testing.T) {
	certDir, srv := writeTestHubTLS(t)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(`{}`)) })
	srv.StartTLS()
	defer srv.Close()

	// A DIFFERENT CA dir: verification must fail even though the dial works.
	foreignDir, foreignSrv := writeTestHubTLS(t)
	foreignSrv.Close()
	f := newForwarderPinnedTo(t, foreignDir, 9443, srv)
	_ = certDir
	if err := f.ForwardRolloutControl(context.Background(), "10.244.0.7", uuid.New(), "canary", "promote", "alice"); err == nil {
		t.Fatal("a peer chaining to a foreign CA must be rejected")
	}
}

// hub#120c: the master's own error text is relayed so the operator sees the
// real reason instead of a bare status.
func TestPodRolloutForwarder_RelaysMasterError(t *testing.T) {
	certDir, srv := writeTestHubTLS(t)
	srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		_, _ = w.Write([]byte(`{"error":"no active rollout for task x"}`))
	})
	srv.StartTLS()
	defer srv.Close()

	f := newForwarderPinnedTo(t, certDir, 9443, srv)
	err := f.ForwardRolloutControl(context.Background(), "10.244.0.7", uuid.New(), "canary", "promote", "alice")
	if err == nil || !strings.Contains(err.Error(), "no active rollout for task x") {
		t.Fatalf("master error must be relayed, got %v", err)
	}
}

// hub#120c: the internal handler refuses on a non-master with the current
// holder so the forwarding standby can follow it.
func TestRolloutControlHandler_NonMasterRefuses(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &rolloutControlHandler{gate: func() bool { return false }, hintFn: func() string { return "10.0.0.9" }}
	r := gin.New()
	h.RegisterRoutes(r)
	body := `{"runId":"` + uuid.New().String() + `","taskName":"canary","action":"promote"}`
	req := httptest.NewRequest(http.MethodPost, "/internal/rollout/control", strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusConflict {
		t.Fatalf("non-master must 409, got %d", w.Code)
	}
	if !strings.Contains(w.Body.String(), `"master":"10.0.0.9"`) {
		t.Fatalf("409 must name the holder: %s", w.Body.String())
	}
}

// hub#120c: a malformed body is a 400, not a 500.
func TestRolloutControlHandler_BadRequest(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := &rolloutControlHandler{gate: func() bool { return true }}
	r := gin.New()
	h.RegisterRoutes(r)
	req := httptest.NewRequest(http.MethodPost, "/internal/rollout/control", strings.NewReader(`{}`))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	if w.Code != http.StatusBadRequest {
		t.Fatalf("empty body must 400, got %d", w.Code)
	}
}

// hubCAFile derives the sibling ca.crt path from the server cert path.
func TestHubCAFile(t *testing.T) {
	if got := hubCAFile("/etc/hub-tls/server.crt"); got != "/etc/hub-tls/ca.crt" {
		t.Fatalf("got %q", got)
	}
	if got := hubCAFile(""); got != "" {
		t.Fatalf("empty cert path must yield empty ca path, got %q", got)
	}
}
