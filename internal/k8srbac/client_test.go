package k8srbac

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"

	certificatesv1 "k8s.io/api/certificates/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes/fake"
	typedcertificatesv1 "k8s.io/client-go/kubernetes/typed/certificates/v1"
	k8stesting "k8s.io/client-go/testing"
)

// fakeCSRClient drives the CSR flow against a fake clientset. The signer is
// simulated with reactors: "approve" marks the condition (the default object
// tracker does not apply subresource updates), and "sign" decides whether and
// when status.certificate appears.
func fakeCSRClient(signed bool, signAfter time.Duration) *fake.Clientset {
	cs := fake.NewSimpleClientset()
	gvr := certificatesv1.SchemeGroupVersion.WithResource("certificatesigningrequests")
	cs.PrependReactor("update", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		u := a.(k8stesting.UpdateAction)
		if a.GetSubresource() != "approval" {
			return false, nil, nil
		}
		return true, u.GetObject(), nil
	})
	cs.PrependReactor("get", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		g := a.(k8stesting.GetAction)
		obj, err := cs.Tracker().Get(gvr, "", g.GetName())
		if err != nil {
			return true, nil, err
		}
		csr := obj.(*certificatesv1.CertificateSigningRequest).DeepCopy()
		age := time.Since(csr.CreationTimestamp.Time)
		if signed && age >= signAfter {
			csr.Status.Certificate = []byte("FAKE-CERT")
		}
		return true, csr, nil
	})
	return cs
}

func csrsIn(cs *fake.Clientset) []string {
	list, err := cs.CertificatesV1().CertificateSigningRequests().List(context.Background(), metav1.ListOptions{})
	if err != nil {
		return []string{"<list error: " + err.Error() + ">"}
	}
	var names []string
	for i := range list.Items {
		names = append(names, list.Items[i].Name)
	}
	return names
}

// The signer never signs (simulated signer outage): the flow must time out
// and remove the CSR so a later-recovering signer cannot mint an untracked
// certificate out of it.
func TestIssueSignedCertificate_TimeoutRemovesCSR(t *testing.T) {
	cs := fakeCSRClient(false /*never signs*/, 0)
	orig := csrSignTimeout
	csrSignTimeout = 30 * time.Millisecond
	csrPollInterval = 5 * time.Millisecond
	t.Cleanup(func() { csrSignTimeout, csrPollInterval = orig, 500*time.Millisecond })

	_, pemBytes, err := newClientKeyAndCSR("alice@example.com", "hash")
	if err != nil {
		t.Fatal(err)
	}
	_, err = issueSignedCertificate(context.Background(), cs.CertificatesV1().CertificateSigningRequests(), pemBytes, csrName("alice@example.com"))
	if err == nil || !strings.Contains(err.Error(), "not signed within") {
		t.Fatalf("expected signer timeout, got %v", err)
	}
	if left := csrsIn(cs); len(left) != 0 {
		t.Fatalf("CSR leaked after signer timeout: %v", left)
	}
}

// The caller cancels while waiting for the signer: the CSR must be removed
// with a context that is not the cancelled one.
func TestIssueSignedCertificate_CallerCancelRemovesCSR(t *testing.T) {
	cs := fakeCSRClient(false, 0)
	_, pemBytes, err := newClientKeyAndCSR("u1", "hash")
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(20 * time.Millisecond)
		cancel()
	}()
	_, err = issueSignedCertificate(ctx, cs.CertificatesV1().CertificateSigningRequests(), pemBytes, csrName("u1"))
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
	if left := csrsIn(cs); len(left) != 0 {
		t.Fatalf("CSR leaked after caller cancel: %v", left)
	}
}

// Approval fails (e.g. a binding admission policy rejects it): the CSR must
// be removed as well.
func TestIssueSignedCertificate_ApprovalFailureRemovesCSR(t *testing.T) {
	cs := fake.NewSimpleClientset()
	cs.PrependReactor("update", "certificatesigningrequests", func(a k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, apierrors.NewForbidden(schema.GroupResource{Group: "certificates.k8s.io", Resource: "certificatesigningrequests"}, "x", errors.New("denied"))
	})
	_, pemBytes, err := newClientKeyAndCSR("u1", "hash")
	if err != nil {
		t.Fatal(err)
	}
	_, err = issueSignedCertificate(context.Background(), cs.CertificatesV1().CertificateSigningRequests(), pemBytes, csrName("u1"))
	if err == nil || !strings.Contains(err.Error(), "approve csr") {
		t.Fatalf("expected approval error, got %v", err)
	}
	if left := csrsIn(cs); len(left) != 0 {
		t.Fatalf("CSR leaked after approval failure: %v", left)
	}
}

// Happy path: the CSR is kept (the signer owns it from here) and the signed
// bytes are returned.
func TestIssueSignedCertificate_SignedKeepsCSR(t *testing.T) {
	cs := fakeCSRClient(true, 0)
	_, pemBytes, err := newClientKeyAndCSR("u1", "hash")
	if err != nil {
		t.Fatal(err)
	}
	cert, err := issueSignedCertificate(context.Background(), cs.CertificatesV1().CertificateSigningRequests(), pemBytes, csrName("u1"))
	if err != nil {
		t.Fatal(err)
	}
	if string(cert) != "FAKE-CERT" {
		t.Fatalf("unexpected certificate %q", cert)
	}
	if left := csrsIn(cs); len(left) != 1 {
		t.Fatalf("expected the signed CSR to remain, got %v", left)
	}
}

// The CSR object name must be a valid DNS-1123 subdomain whatever the user
// typed as subject id (the common name embeds it verbatim), and it must be
// stable so Revoke can address the same object.
func TestCSRName_IsDNS1123AndStable(t *testing.T) {
	for _, cn := range []string{
		"Alice", "alice@example.com", "3f2a-User_01", "用户-①", strings.Repeat("x", 300),
	} {
		name := csrName(cn)
		if !strings.HasPrefix(name, csrNamePrefix) || len(name) != len(csrNamePrefix)+32 {
			t.Fatalf("csrName(%q) = %q: want prefix %q + 32 hex chars", cn, name, csrNamePrefix)
		}
		for _, r := range name {
			ok := (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') || r == '-'
			if !ok {
				t.Fatalf("csrName(%q) = %q contains %q, not DNS-1123", cn, name, r)
			}
		}
		if name != csrName(cn) {
			t.Fatalf("csrName(%q) is not stable", cn)
		}
	}
	if csrName("a") == csrName("b") {
		t.Fatal("distinct common names collided")
	}
	sum := sha256.Sum256([]byte("a"))
	if want := csrNamePrefix + hex.EncodeToString(sum[:16]); csrName("a") != want {
		t.Fatalf("csrName(a) = %q, want %q", csrName("a"), want)
	}
}

// The production code passes the concrete client-go CSR interface; keep the
// assignment so a future signature drift fails at compile time.
var _ csrClient = typedcertificatesv1.CertificateSigningRequestInterface(nil)
