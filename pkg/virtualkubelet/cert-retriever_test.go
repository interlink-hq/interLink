package virtualkubelet

import (
	"context"
	"crypto/ed25519"
	cryptorand "crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"fmt"
	"math/big"
	"net"
	"sync"
	"testing"
	"time"

	certificates "k8s.io/api/certificates/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const (
	testNodeName   = "test-node"
	testSignerName = "kubernetes.io/kubelet-serving"
)

// generateCSRRequest creates a valid CSR request for testing
func generateCSRRequest(commonName string) []byte {
	// Generate a key pair
	_, privateKey, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		panic(fmt.Sprintf("failed to generate key pair: %v", err))
	}

	// Create CSR template
	template := &x509.CertificateRequest{
		Subject: pkix.Name{
			CommonName:   commonName,
			Organization: []string{"system:nodes"},
		},
	}

	// Create the CSR
	csrDER, err := x509.CreateCertificateRequest(cryptorand.Reader, template, privateKey)
	if err != nil {
		panic(fmt.Sprintf("failed to create CSR: %v", err))
	}

	// Encode to PEM
	csrPEM := pem.EncodeToMemory(&pem.Block{
		Type:  "CERTIFICATE REQUEST",
		Bytes: csrDER,
	})

	return csrPEM
}

func TestCleanupOldCSRs(t *testing.T) {
	ctx := context.Background()
	nodeName := testNodeName
	signerName := testSignerName
	expectedUsername := fmt.Sprintf("system:node:%s", nodeName)
	expectedCommonName := fmt.Sprintf("system:node:%s", nodeName)
	otherNodeCommonName := "system:node:other-node"

	tests := []struct {
		name            string
		existingCSRs    []certificates.CertificateSigningRequest
		expectedDeletes int
		description     string
	}{
		{
			name: "cleanup approved and issued CSR",
			existingCSRs: []certificates.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-test-1",
						CreationTimestamp: metav1.Now(),
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   expectedUsername,
						SignerName: signerName,
						Request:    generateCSRRequest(expectedCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{
							{
								Type:   certificates.CertificateApproved,
								Status: testConditionTrue,
							},
						},
						Certificate: []byte("fake-cert"),
					},
				},
			},
			expectedDeletes: 1,
			description:     "Should delete approved and issued CSR",
		},
		{
			name: "cleanup denied CSR",
			existingCSRs: []certificates.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-test-2",
						CreationTimestamp: metav1.Now(),
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   expectedUsername,
						SignerName: signerName,
						Request:    generateCSRRequest(expectedCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{
							{
								Type:   certificates.CertificateDenied,
								Status: testConditionTrue,
							},
						},
					},
				},
			},
			expectedDeletes: 1,
			description:     "Should delete denied CSR",
		},
		{
			name: "cleanup stale pending CSR",
			existingCSRs: []certificates.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-test-3",
						CreationTimestamp: metav1.Time{Time: time.Now().Add(-10 * time.Minute)},
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   expectedUsername,
						SignerName: signerName,
						Request:    generateCSRRequest(expectedCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{},
					},
				},
			},
			expectedDeletes: 1,
			description:     "Should delete pending CSR older than 5 minutes",
		},
		{
			name: "cleanup all CSRs with matching signer and Common Name",
			existingCSRs: []certificates.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-test-4",
						CreationTimestamp: metav1.Now(),
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   expectedUsername,
						SignerName: signerName,
						Request:    generateCSRRequest(expectedCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{},
					},
				},
			},
			expectedDeletes: 1,
			description:     "Should delete all CSRs with matching signer and Common Name",
		},
		{
			name: "ignore CSRs from other nodes",
			existingCSRs: []certificates.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-other-node",
						CreationTimestamp: metav1.Now(),
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   "system:node:other-node",
						SignerName: signerName,
						Request:    generateCSRRequest(otherNodeCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{
							{
								Type:   certificates.CertificateApproved,
								Status: testConditionTrue,
							},
						},
						Certificate: []byte("fake-cert"),
					},
				},
			},
			expectedDeletes: 0,
			description:     "Should not delete CSRs from other nodes (different Common Name)",
		},
		{
			name: "cleanup multiple CSRs",
			existingCSRs: []certificates.CertificateSigningRequest{
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-test-5",
						CreationTimestamp: metav1.Now(),
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   expectedUsername,
						SignerName: signerName,
						Request:    generateCSRRequest(expectedCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{
							{
								Type:   certificates.CertificateApproved,
								Status: testConditionTrue,
							},
						},
						Certificate: []byte("fake-cert"),
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-test-6",
						CreationTimestamp: metav1.Now(),
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   expectedUsername,
						SignerName: signerName,
						Request:    generateCSRRequest(expectedCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{
							{
								Type:   certificates.CertificateDenied,
								Status: testConditionTrue,
							},
						},
					},
				},
				{
					ObjectMeta: metav1.ObjectMeta{
						Name:              "csr-test-7",
						CreationTimestamp: metav1.Time{Time: time.Now().Add(-10 * time.Minute)},
					},
					Spec: certificates.CertificateSigningRequestSpec{
						Username:   expectedUsername,
						SignerName: signerName,
						Request:    generateCSRRequest(expectedCommonName),
					},
					Status: certificates.CertificateSigningRequestStatus{
						Conditions: []certificates.CertificateSigningRequestCondition{},
					},
				},
			},
			expectedDeletes: 3,
			description:     "Should delete multiple old CSRs",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create fake client with existing CSRs
			kubeClient := fake.NewSimpleClientset()
			for _, csr := range tt.existingCSRs {
				_, err := kubeClient.CertificatesV1().CertificateSigningRequests().Create(ctx, &csr, metav1.CreateOptions{})
				if err != nil {
					t.Fatalf("Failed to create test CSR: %v", err)
				}
			}

			// Run cleanup
			err := cleanupOldCSRs(ctx, kubeClient, signerName, nodeName)
			if err != nil {
				t.Errorf("cleanupOldCSRs returned error: %v", err)
			}

			// Verify the expected number of CSRs were deleted
			remainingCSRs, err := kubeClient.CertificatesV1().CertificateSigningRequests().List(ctx, metav1.ListOptions{})
			if err != nil {
				t.Fatalf("Failed to list CSRs: %v", err)
			}

			actualDeletes := len(tt.existingCSRs) - len(remainingCSRs.Items)
			if actualDeletes != tt.expectedDeletes {
				t.Errorf("%s: expected %d deletions, got %d", tt.description, tt.expectedDeletes, actualDeletes)
			}
		})
	}
}

func TestCleanupOldCSRs_EmptyList(t *testing.T) {
	ctx := context.Background()
	nodeName := testNodeName
	signerName := testSignerName
	kubeClient := fake.NewSimpleClientset()

	// Should not error when there are no CSRs
	err := cleanupOldCSRs(ctx, kubeClient, signerName, nodeName)
	if err != nil {
		t.Errorf("cleanupOldCSRs should not error with empty CSR list: %v", err)
	}
}

// certificateValidBetween returns a self-signed certificate valid from
// notBefore to notAfter
func certificateValidBetween(t *testing.T, notBefore, notAfter time.Time) *tls.Certificate {
	t.Helper()
	publicKey, privateKey, err := ed25519.GenerateKey(cryptorand.Reader)
	if err != nil {
		t.Fatalf("failed to generate key pair: %v", err)
	}
	template := &x509.Certificate{
		Subject:      pkix.Name{CommonName: "system:node:test-node"},
		SerialNumber: big.NewInt(1),
		NotBefore:    notBefore,
		NotAfter:     notAfter,
	}
	der, err := x509.CreateCertificate(cryptorand.Reader, template, template, publicKey, privateKey)
	if err != nil {
		t.Fatalf("failed to create certificate: %v", err)
	}
	return &tls.Certificate{Certificate: [][]byte{der}, PrivateKey: privateKey}
}

func TestMonitorCSRWithExistingCertificate(t *testing.T) {
	tests := []struct {
		name      string
		notBefore time.Duration
		notAfter  time.Duration
		wantCSR   bool
	}{
		{
			name:      "early in its lifetime, no CSR until renewal",
			notBefore: -time.Hour,
			notAfter:  9 * time.Hour,
			wantCSR:   false,
		},
		{
			name:      "past 80% of its lifetime, CSR right away",
			notBefore: -9 * time.Hour,
			notAfter:  time.Hour,
			wantCSR:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now := time.Now()
			kubeClient := fake.NewSimpleClientset()
			// The fake clientset ignores GenerateName
			kubeClient.PrependReactor("create", "certificatesigningrequests", func(action k8stesting.Action) (bool, runtime.Object, error) {
				csr := action.(k8stesting.CreateAction).GetObject().(*certificates.CertificateSigningRequest)
				if csr.Name == "" {
					csr.Name = csr.GenerateName + "0"
				}
				return false, nil, nil
			})
			mgr := &persistentCSRManager{
				kubeClient:   kubeClient,
				signerName:   testSignerName,
				nodeName:     testNodeName,
				pollInterval: 10 * time.Millisecond,
				cert:         certificateValidBetween(t, now.Add(tt.notBefore), now.Add(tt.notAfter)),
			}

			ctx, cancel := context.WithTimeout(context.Background(), 500*time.Millisecond)
			defer cancel()
			done := make(chan struct{})
			go func() {
				defer close(done)
				mgr.monitorCSR(ctx)
			}()
			<-done

			csrs, err := kubeClient.CertificatesV1().CertificateSigningRequests().List(context.Background(), metav1.ListOptions{})
			if err != nil {
				t.Fatalf("Failed to list CSRs: %v", err)
			}
			if gotCSR := len(csrs.Items) > 0; gotCSR != tt.wantCSR {
				t.Errorf("CSR created = %v, want %v", gotCSR, tt.wantCSR)
			}
		})
	}
}

func TestSelfSignedCertificateRetrieverConcurrentHandshakes(t *testing.T) {
	retriever := NewSelfSignedCertificateRetriever("vk-node", net.ParseIP("10.0.0.1"))

	const handshakes = 16
	certs := make([]*tls.Certificate, handshakes)
	var wg sync.WaitGroup
	for i := range handshakes {
		wg.Add(1)
		go func() {
			defer wg.Done()
			cert, err := retriever(nil)
			if err != nil {
				t.Errorf("retriever returned error: %v", err)
				return
			}
			certs[i] = cert
		}()
	}
	wg.Wait()

	// Every handshake gets the one cached certificate
	for i, cert := range certs {
		if cert != certs[0] {
			t.Fatalf("handshake %d got a different certificate than handshake 0", i)
		}
	}
}
