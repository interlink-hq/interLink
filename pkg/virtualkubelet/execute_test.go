package virtualkubelet

import (
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	types "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/propagation"
	oteltrace "go.opentelemetry.io/otel/trace"
	authenticationv1 "k8s.io/api/authentication/v1"
	v1 "k8s.io/api/core/v1"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const testNamespace = "test-ns"

// Literals shared by the tests of this package. They live in one block so each
// value is written once; where the production code already names a value
// (valueTrue, nvidiaGPU, virtualNodeNoScheduleTaint) the tests reuse that
// constant instead of adding a second name for it.
const (
	// Object names.
	testPodName        = "test-pod"
	testPodDefaultName = "pod-default"
	testShadowName     = "shadow-nb"
	testAppName        = "app"

	// ConfigMap / secret keys and values.
	testConfigMapName       = "my-config"
	testConfigKey1          = "key1"
	testConfigKey2          = "key2"
	testCACrtKey            = "ca.crt"
	testOverrideCert        = "OVERRIDE-CERT"
	testLogLevelEnv         = "LOG_LEVEL"
	testSSHKeySecret        = "hpc-ssh-key"
	testKnownHostsConfigMap = "hpc-known-hosts"
	testConfigValue1        = "value1"
	testConfigValue2        = "value2"
	testMappedKey1          = "mapped-key1"
	testMissingKey          = "missing-key"

	// Downward API field paths and projected volume entries.
	testFieldPathMetadataName        = "metadata.name"
	testFieldPathMetadataLabels      = "metadata.labels"
	testFieldPathMetadataAnnotations = "metadata.annotations"
	testPodNamePath                  = "pod-name"
	testLabelsPath                   = "labels"
	testAnnotationsPath              = "annotations"
	testAnnotationValue              = "value"

	// Node capacity, accelerator and taint values.
	testGPUModel             = "A100"
	testMemoryQuantity       = "32Gi"
	testMilliQuantity        = "500m"
	testTaintEffectNoExecute = "NoExecute"
	testTaintKeyExisting     = "existing"
	testTaintKeyPlugin       = "plugin"
	testTaintValueNew        = "new"
	testTaintValueOld        = "old"

	// Status and annotation values.
	testConditionTrue     = "True"
	testMeshDisabledValue = "disabled"
)

func TestInjectTraceContext(t *testing.T) {
	previousPropagator := otel.GetTextMapPropagator()
	otel.SetTextMapPropagator(propagation.TraceContext{})
	t.Cleanup(func() { otel.SetTextMapPropagator(previousPropagator) })

	spanContext := oteltrace.NewSpanContext(oteltrace.SpanContextConfig{
		TraceID:    oteltrace.TraceID{1, 2, 3},
		SpanID:     oteltrace.SpanID{4, 5, 6},
		TraceFlags: oteltrace.FlagsSampled,
	})
	ctx := oteltrace.ContextWithSpanContext(context.Background(), spanContext)
	req := httptest.NewRequest(http.MethodPost, "/create", nil)

	req = injectTraceContext(ctx, req)

	assert.Equal(t, "00-"+spanContext.TraceID().String()+"-"+spanContext.SpanID().String()+"-01", req.Header.Get("traceparent"))
	assert.Equal(t, spanContext, oteltrace.SpanContextFromContext(req.Context()))
}

// unixSocketRoundTripper rewrites http+unix URLs to http://unix so the underlying
// transport can dial the configured unix socket.
type unixSocketRoundTripper struct {
	transport http.RoundTripper
}

func (rt *unixSocketRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	if strings.HasPrefix(req.URL.Scheme, "http+unix") {
		req.URL.Scheme = "http"
		req.URL.Host = "unix"
	}
	return rt.transport.RoundTrip(req)
}

// newUnixTestServer starts an httptest.Server backed by a unix socket and returns
// the server, a base URL using the http+unix scheme (safe per isSafeURL), and an
// HTTP client that routes requests to that socket.
func newUnixTestServer(t *testing.T, handler http.Handler) (*httptest.Server, string, *http.Client) {
	t.Helper()
	socketPath := filepath.Join(t.TempDir(), "test.sock")
	l, err := net.Listen("unix", socketPath)
	require.NoError(t, err)

	server := httptest.NewUnstartedServer(handler)
	server.Listener = l
	server.Start()

	dialer := &net.Dialer{}
	transport := &http.Transport{
		DialContext: func(ctx context.Context, _, addr string) (net.Conn, error) {
			if strings.HasPrefix(addr, "unix:") {
				return dialer.DialContext(ctx, "unix", socketPath)
			}
			return dialer.DialContext(ctx, "tcp", addr)
		},
	}
	client := &http.Client{Transport: &unixSocketRoundTripper{transport}}

	return server, "http+unix:///", client
}

func TestIsSafeURL(t *testing.T) {
	tests := []struct {
		name     string
		rawurl   string
		expected bool
	}{
		{name: "http URL", rawurl: "http://example.com/path", expected: true},
		{name: "https URL", rawurl: "https://example.com/path", expected: true},
		{name: "http+unix URL", rawurl: "http+unix:///var/run/plugin.sock:/status", expected: true},
		{name: "ftp URL", rawurl: "ftp://example.com", expected: false},
		{name: "invalid URL", rawurl: "://bad", expected: false},
		{name: "localhost http", rawurl: "http://localhost/path", expected: true},
		{name: "127.0.0.1 http", rawurl: "http://127.0.0.1/path", expected: true},
		{name: "::1 http", rawurl: "http://[::1]/path", expected: true},
		{name: ".internal domain", rawurl: "http://service.internal/path", expected: true},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := isSafeURL(tt.rawurl)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestGetSidecarEndpoint(t *testing.T) {
	ctx := context.Background()
	tests := []struct {
		name          string
		interlinkURL  string
		interlinkPort string
		expected      string
	}{
		{
			name:          "HTTP URL",
			interlinkURL:  "http://localhost",
			interlinkPort: "3000",
			expected:      "http://localhost:3000",
		},
		{
			name:          "HTTPS URL",
			interlinkURL:  "https://interlink-api.example.com",
			interlinkPort: "8443",
			expected:      "https://interlink-api.example.com:8443",
		},
		{
			name:          "Unix socket",
			interlinkURL:  "unix:///var/run/interlink.sock",
			interlinkPort: "",
			expected:      "http://unix",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := getSidecarEndpoint(ctx, tt.interlinkURL, tt.interlinkPort)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestCreateTLSHTTPClient(t *testing.T) {
	ctx := context.Background()

	tests := []struct {
		name      string
		tlsConfig TLSConfig
		expectTLS bool
		wantErr   bool
	}{
		{
			name: "TLS disabled",
			tlsConfig: TLSConfig{
				Enabled: false,
			},
			expectTLS: false,
			wantErr:   false,
		},
		{
			name: "TLS enabled without certs",
			tlsConfig: TLSConfig{
				Enabled: true,
			},
			expectTLS: true,
			wantErr:   false,
		},
		{
			name: "TLS enabled with non-existent CA cert",
			tlsConfig: TLSConfig{
				Enabled:    true,
				CACertFile: "/non/existent/ca.crt",
			},
			expectTLS: false,
			wantErr:   true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			client, err := createTLSHTTPClient(ctx, tt.tlsConfig)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.NotNil(t, client)

			if !tt.expectTLS {
				// Default client has no custom transport
				assert.Equal(t, http.DefaultClient, client)
			} else {
				// Custom client with TLS transport
				assert.NotEqual(t, http.DefaultClient, client)
			}
		})
	}
}

func TestDoRequestWithClient(t *testing.T) {
	testServer, baseURL, client := newUnixTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Verify headers
		assert.Equal(t, "application/json", r.Header.Get("Content-Type"))

		authHeader := r.Header.Get("Authorization")
		if authHeader != "" {
			assert.Contains(t, authHeader, "Bearer")
		}

		w.WriteHeader(http.StatusOK)
		if _, err := w.Write([]byte(`{"status":"ok"}`)); err != nil {
			panic(err)
		}
	}))
	defer testServer.Close()

	// Allow loopback URLs for the test server
	origChecker := urlSafetyChecker
	urlSafetyChecker = func(string) bool { return true }
	defer func() { urlSafetyChecker = origChecker }()

	tests := []struct {
		name    string
		token   string
		wantErr bool
	}{
		{
			name:    "request without token",
			token:   "",
			wantErr: false,
		},
		{
			name:    "request with token",
			token:   "test-token-123",
			wantErr: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			req, err := http.NewRequest(http.MethodGet, baseURL, nil)
			require.NoError(t, err)

			resp, err := doRequestWithClient(req, tt.token, client)

			if tt.wantErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.NotNil(t, resp)
			assert.Equal(t, http.StatusOK, resp.StatusCode)
			resp.Body.Close()
		})
	}
}

func TestDeleteRequestHonoursContextCancellation(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		// The request body has to be drained before waiting. net/http starts the
		// background read that notices a disconnected client only once the body has
		// been consumed, so a handler blocking on an unread body never sees its
		// context cancelled, never returns, and the server.Close() below waits for
		// it until the whole package times out.
		if _, err := io.Copy(io.Discard, r.Body); err != nil {
			t.Errorf("draining the request body failed: %v", err)
		}

		select {
		case <-r.Context().Done():
		// Never reached unless the cancellation stops propagating again: it is here
		// so that such a regression fails this test instead of hanging the suite.
		case <-time.After(10 * time.Second):
		}
	}))
	defer server.Close()

	host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{UID: "test-pod-uid"}}
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(10 * time.Millisecond)
		cancel()
	}()

	_, err = deleteRequest(ctx, Config{
		InterlinkURL:  "http://" + host,
		InterlinkPort: port,
	}, pod, "")
	require.Error(t, err)
	assert.ErrorIs(t, err, context.Canceled)
}

func TestAddSessionContext(t *testing.T) {
	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	sessionID := "test-session-123"

	AddSessionContext(req, sessionID)

	got := req.Header.Get("InterLink-Http-Session")
	assert.Equal(t, sessionID, got)
}

func TestGetSessionContextMessage(t *testing.T) {
	tests := []struct {
		name           string
		sessionContext string
		expected       string
	}{
		{
			name:           "normal session context",
			sessionContext: "CreatePod#12345",
			expected:       "HTTP InterLink session CreatePod#12345: ",
		},
		{
			name:           "empty session context",
			sessionContext: "",
			expected:       "HTTP InterLink session : ",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := GetSessionContextMessage(tt.sessionContext)
			assert.Equal(t, tt.expected, got)
		})
	}
}

func TestRemoteExecutionHandleProjectedSourceServiceAccountToken(t *testing.T) {
	const testTokenPath = "token"
	ctx := context.Background()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: testNamespace,
			UID:       "token-pod-uid",
		},
		Spec: v1.PodSpec{
			ServiceAccountName: "svc-account",
		},
	}

	tests := []struct {
		name              string
		audience          string
		expectedAudiences []string
	}{
		{
			name:              "no audience requests the API server default audiences",
			audience:          "",
			expectedAudiences: nil,
		},
		{
			name:              "audience is requested for the token",
			audience:          "vault",
			expectedAudiences: []string{"vault"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			fakeClient := fake.NewSimpleClientset()
			var requested *authenticationv1.TokenRequest
			fakeClient.PrependReactor("create", "serviceaccounts", func(action k8stesting.Action) (bool, runtime.Object, error) {
				createAction, ok := action.(k8stesting.CreateAction)
				if !ok || createAction.GetSubresource() != "token" {
					return false, nil, nil
				}
				requested = createAction.GetObject().(*authenticationv1.TokenRequest).DeepCopy()
				response := requested.DeepCopy()
				response.Status.Token = "token-for-" + strings.Join(requested.Spec.Audiences, ",")
				return true, response, nil
			})

			source := v1.VolumeProjection{
				ServiceAccountToken: &v1.ServiceAccountTokenProjection{
					Audience: tt.audience,
					Path:     testTokenPath,
				},
			}
			projectedVolume := &v1.ConfigMap{Data: map[string]string{}}

			err := remoteExecutionHandleProjectedSource(ctx, &Provider{clientSet: fakeClient}, pod, source, projectedVolume)
			require.NoError(t, err)

			require.NotNil(t, requested)
			assert.Equal(t, tt.expectedAudiences, requested.Spec.Audiences)
			require.NotNil(t, requested.Spec.BoundObjectRef)
			assert.Equal(t, "Pod", requested.Spec.BoundObjectRef.Kind)
			assert.Equal(t, pod.UID, requested.Spec.BoundObjectRef.UID)
			assert.Equal(t, "token-for-"+tt.audience, projectedVolume.Data[testTokenPath])
		})
	}
}

func TestRemoteExecutionHandleProjectedSourceConfigMap(t *testing.T) {
	ctx := context.Background()
	namespace := testNamespace

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
		},
	}

	tests := []struct {
		name          string
		configMapName string
		configMapData map[string]string
		sourceItems   []v1.KeyToPath
		overrideCaCrt string
		optional      bool
		expectedData  map[string]string
		expectErr     bool
	}{
		{
			name:          "configmap without items projects all keys",
			configMapName: testConfigMapName,
			configMapData: map[string]string{
				testConfigKey1: testConfigValue1,
				testConfigKey2: testConfigValue2,
			},
			sourceItems:   nil,
			overrideCaCrt: "",
			expectedData: map[string]string{
				testConfigKey1: testConfigValue1,
				testConfigKey2: testConfigValue2,
			},
		},
		{
			name:          "configmap with items projects only specified keys",
			configMapName: testConfigMapName,
			configMapData: map[string]string{
				testConfigKey1: testConfigValue1,
				testConfigKey2: testConfigValue2,
				"key3":         "value3",
			},
			sourceItems: []v1.KeyToPath{
				{Key: testConfigKey1, Path: testMappedKey1},
				{Key: testConfigKey2, Path: "mapped-key2"},
			},
			overrideCaCrt: "",
			expectedData: map[string]string{
				testMappedKey1: testConfigValue1,
				"mapped-key2":  testConfigValue2,
			},
		},
		{
			name:          "kube-root-ca.crt without items uses override and default path",
			configMapName: "kube-root-ca.crt",
			configMapData: nil,
			sourceItems:   nil,
			overrideCaCrt: testOverrideCert,
			expectedData: map[string]string{
				testCACrtKey: testOverrideCert,
			},
		},
		{
			name:          "kube-root-ca.crt with items uses override value at specified paths",
			configMapName: "kube-root-ca.crt",
			configMapData: nil,
			sourceItems: []v1.KeyToPath{
				{Key: testCACrtKey, Path: testCACrtKey},
			},
			overrideCaCrt: testOverrideCert,
			expectedData: map[string]string{
				testCACrtKey: testOverrideCert,
			},
		},
		{
			name:          "configmap without items with multiline value preserves newlines",
			configMapName: testConfigMapName,
			configMapData: map[string]string{
				testCACrtKey: "-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END CERTIFICATE-----\n",
			},
			sourceItems:   nil,
			overrideCaCrt: "",
			expectedData: map[string]string{
				testCACrtKey: "-----BEGIN CERTIFICATE-----\nMIIBIjAN\n-----END CERTIFICATE-----\n",
			},
		},
		{
			name:          "missing key in items returns error",
			configMapName: testConfigMapName,
			configMapData: map[string]string{
				testConfigKey1: testConfigValue1,
			},
			sourceItems: []v1.KeyToPath{
				{Key: testMissingKey, Path: "some-path"},
			},
			overrideCaCrt: "",
			expectedData:  nil,
			expectErr:     true,
		},
		{
			name:          "missing key in items of optional configmap is skipped",
			configMapName: testConfigMapName,
			configMapData: map[string]string{
				testConfigKey1: testConfigValue1,
			},
			sourceItems: []v1.KeyToPath{
				{Key: testConfigKey1, Path: testConfigKey1},
				{Key: testMissingKey, Path: "some-path"},
			},
			optional: true,
			expectedData: map[string]string{
				testConfigKey1: testConfigValue1,
			},
		},
		{
			name:          "missing configmap returns error",
			configMapName: testConfigMapName,
			configMapData: nil,
			expectedData:  nil,
			expectErr:     true,
		},
		{
			name:          "missing optional configmap projects no keys",
			configMapName: testConfigMapName,
			configMapData: nil,
			optional:      true,
			expectedData:  map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a fake k8s client and pre-populate it with the ConfigMap.
			fakeClient := fake.NewSimpleClientset()
			if tt.configMapData != nil {
				cm := &v1.ConfigMap{
					ObjectMeta: metav1.ObjectMeta{
						Name:      tt.configMapName,
						Namespace: namespace,
					},
					Data: tt.configMapData,
				}
				_, err := fakeClient.CoreV1().ConfigMaps(namespace).Create(ctx, cm, metav1.CreateOptions{})
				require.NoError(t, err)
			}

			p := &Provider{
				clientSet: fakeClient,
				config: Config{
					KubernetesAPICaCrt: tt.overrideCaCrt,
				},
			}

			optional := tt.optional
			source := v1.VolumeProjection{
				ConfigMap: &v1.ConfigMapProjection{
					LocalObjectReference: v1.LocalObjectReference{Name: tt.configMapName},
					Items:                tt.sourceItems,
					Optional:             &optional,
				},
			}

			projectedVolume := &v1.ConfigMap{
				Data: make(map[string]string),
			}

			err := remoteExecutionHandleProjectedSource(ctx, p, pod, source, projectedVolume)

			if tt.expectErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedData, projectedVolume.Data)
		})
	}
}

func TestRemoteExecutionHandleProjectedSourceSecret(t *testing.T) {
	const testSecretName = "my-secret"
	ctx := context.Background()
	namespace := testNamespace

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
		},
	}

	tests := []struct {
		name         string
		secretData   map[string][]byte
		sourceItems  []v1.KeyToPath
		optional     bool
		expectedData map[string]string
		expectErr    bool
	}{
		{
			name: "secret without items projects all keys",
			secretData: map[string][]byte{
				testConfigKey1: []byte(testConfigValue1),
				testConfigKey2: []byte(testConfigValue2),
			},
			expectedData: map[string]string{
				testConfigKey1: testConfigValue1,
				testConfigKey2: testConfigValue2,
			},
		},
		{
			name: "secret with items projects only specified keys",
			secretData: map[string][]byte{
				testConfigKey1: []byte(testConfigValue1),
				testConfigKey2: []byte(testConfigValue2),
				"key3":         []byte("value3"),
			},
			sourceItems: []v1.KeyToPath{
				{Key: testConfigKey1, Path: testMappedKey1},
				{Key: testConfigKey2, Path: "nested/mapped-key2"},
			},
			expectedData: map[string]string{
				testMappedKey1:       testConfigValue1,
				"nested/mapped-key2": testConfigValue2,
			},
		},
		{
			name: "missing key in items returns error",
			secretData: map[string][]byte{
				testConfigKey1: []byte(testConfigValue1),
			},
			sourceItems: []v1.KeyToPath{
				{Key: testMissingKey, Path: testMissingKey},
			},
			expectErr: true,
		},
		{
			name: "missing key in items of optional secret is skipped",
			secretData: map[string][]byte{
				testConfigKey1: []byte(testConfigValue1),
			},
			sourceItems: []v1.KeyToPath{
				{Key: testConfigKey1, Path: testConfigKey1},
				{Key: testMissingKey, Path: testMissingKey},
			},
			optional: true,
			expectedData: map[string]string{
				testConfigKey1: testConfigValue1,
			},
		},
		{
			name:      "missing secret returns error",
			expectErr: true,
		},
		{
			name:         "missing optional secret projects no keys",
			optional:     true,
			expectedData: map[string]string{},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			// Create a fake k8s client and pre-populate it with the Secret.
			fakeClient := fake.NewSimpleClientset()
			if tt.secretData != nil {
				secret := &v1.Secret{
					ObjectMeta: metav1.ObjectMeta{
						Name:      testSecretName,
						Namespace: namespace,
					},
					Data: tt.secretData,
				}
				_, err := fakeClient.CoreV1().Secrets(namespace).Create(ctx, secret, metav1.CreateOptions{})
				require.NoError(t, err)
			}

			p := &Provider{clientSet: fakeClient}

			optional := tt.optional
			source := v1.VolumeProjection{
				Secret: &v1.SecretProjection{
					LocalObjectReference: v1.LocalObjectReference{Name: testSecretName},
					Items:                tt.sourceItems,
					Optional:             &optional,
				},
			}

			projectedVolume := &v1.ConfigMap{
				Data: make(map[string]string),
			}

			err := remoteExecutionHandleProjectedSource(ctx, p, pod, source, projectedVolume)

			if tt.expectErr {
				assert.Error(t, err)
				return
			}

			require.NoError(t, err)
			assert.Equal(t, tt.expectedData, projectedVolume.Data)
		})
	}
}

func TestRemoteExecutionHandleProjectedSourceBinary(t *testing.T) {
	const testSourceName = "binary-source"
	ctx := context.Background()
	const (
		textKey   = "text"
		binKey    = "bin"
		textValue = "plain"
	)
	binary := []byte{0xff, 0xfe, 0x00, 0x80, 'a'}

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNamespace}}
	meta := metav1.ObjectMeta{Name: testSourceName, Namespace: testNamespace}
	fakeClient := fake.NewSimpleClientset(
		// A Secret keeps every value in Data, the non-UTF-8 one must still end up as BinaryData.
		&v1.Secret{ObjectMeta: meta, Data: map[string][]byte{textKey: []byte(textValue), binKey: binary}},
		// A ConfigMap keeps binary values in BinaryData, which must be projected too.
		&v1.ConfigMap{ObjectMeta: meta, Data: map[string]string{textKey: textValue}, BinaryData: map[string][]byte{binKey: binary}},
	)
	p := &Provider{clientSet: fakeClient}

	sources := map[string]func(items []v1.KeyToPath) v1.VolumeProjection{
		"secret": func(items []v1.KeyToPath) v1.VolumeProjection {
			return v1.VolumeProjection{Secret: &v1.SecretProjection{
				LocalObjectReference: v1.LocalObjectReference{Name: testSourceName}, Items: items,
			}}
		},
		"configmap": func(items []v1.KeyToPath) v1.VolumeProjection {
			return v1.VolumeProjection{ConfigMap: &v1.ConfigMapProjection{
				LocalObjectReference: v1.LocalObjectReference{Name: testSourceName}, Items: items,
			}}
		},
	}

	tests := []struct {
		name         string
		items        []v1.KeyToPath
		expectedData map[string]string
		expectedBin  map[string][]byte
	}{
		{
			name:         "all keys",
			expectedData: map[string]string{textKey: textValue},
			expectedBin:  map[string][]byte{binKey: binary},
		},
		{
			name:         "mapped keys",
			items:        []v1.KeyToPath{{Key: textKey, Path: "t/text"}, {Key: binKey, Path: "b/bin"}},
			expectedData: map[string]string{"t/text": textValue},
			expectedBin:  map[string][]byte{"b/bin": binary},
		},
	}

	for kind, source := range sources {
		for _, tt := range tests {
			t.Run(kind+"/"+tt.name, func(t *testing.T) {
				projectedVolume := &v1.ConfigMap{Data: make(map[string]string)}
				require.NoError(t, remoteExecutionHandleProjectedSource(ctx, p, pod, source(tt.items), projectedVolume))

				// The volume travels to the plugin as JSON, so check the values survive a round trip.
				raw, err := json.Marshal(projectedVolume)
				require.NoError(t, err)
				var decoded v1.ConfigMap
				require.NoError(t, json.Unmarshal(raw, &decoded))
				assert.Equal(t, tt.expectedData, decoded.Data)
				assert.Equal(t, tt.expectedBin, decoded.BinaryData)
			})
		}
	}
}

func TestRemoteExecutionHandleProjectedSourceDownwardAPIFieldRef(t *testing.T) {
	ctx := context.Background()
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testPodName,
			Namespace:   testNamespace,
			UID:         "uid-1234",
			Labels:      map[string]string{testAppName: "demo", "tier": "backend"},
			Annotations: map[string]string{"my.annotation/key": testAnnotationValue},
		},
		Spec: v1.PodSpec{
			NodeName:           "node-a",
			ServiceAccountName: "svc-account",
		},
		Status: v1.PodStatus{
			PodIP:  "10.42.0.15",
			HostIP: "172.18.0.20",
		},
	}
	source := v1.VolumeProjection{
		DownwardAPI: &v1.DownwardAPIProjection{
			Items: []v1.DownwardAPIVolumeFile{
				{Path: testPodNamePath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataName}},
				{Path: "namespace", FieldRef: &v1.ObjectFieldSelector{FieldPath: "metadata.namespace"}},
				{Path: "uid", FieldRef: &v1.ObjectFieldSelector{FieldPath: "metadata.uid"}},
				{Path: testLabelsPath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataLabels}},
				{Path: testAnnotationsPath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataAnnotations}},
				{Path: "node-name", FieldRef: &v1.ObjectFieldSelector{FieldPath: "spec.nodeName"}},
				{Path: "sa-name", FieldRef: &v1.ObjectFieldSelector{FieldPath: "spec.serviceAccountName"}},
				{Path: "pod-ip", FieldRef: &v1.ObjectFieldSelector{FieldPath: "status.podIP"}},
				{Path: "host-ip", FieldRef: &v1.ObjectFieldSelector{FieldPath: "status.hostIP"}},
				{Path: "tier", FieldRef: &v1.ObjectFieldSelector{FieldPath: "metadata.labels['tier']"}},
				{Path: "annotation", FieldRef: &v1.ObjectFieldSelector{FieldPath: "metadata.annotations['my.annotation/key']"}},
			},
		},
	}
	projectedVolume := &v1.ConfigMap{Data: map[string]string{}}

	err := remoteExecutionHandleProjectedSource(ctx, &Provider{}, pod, source, projectedVolume)
	require.NoError(t, err)

	assert.Equal(t, testPodName, projectedVolume.Data[testPodNamePath])
	assert.Equal(t, testNamespace, projectedVolume.Data["namespace"])
	assert.Equal(t, "uid-1234", projectedVolume.Data["uid"])
	assert.Equal(t, "app=\"demo\"\ntier=\"backend\"\n", projectedVolume.Data[testLabelsPath])
	assert.Equal(t, "my.annotation/key=\"value\"\n", projectedVolume.Data[testAnnotationsPath])
	assert.Equal(t, "node-a", projectedVolume.Data["node-name"])
	assert.Equal(t, "svc-account", projectedVolume.Data["sa-name"])
	assert.Equal(t, "10.42.0.15", projectedVolume.Data["pod-ip"])
	assert.Equal(t, "172.18.0.20", projectedVolume.Data["host-ip"])
	assert.Equal(t, "backend", projectedVolume.Data["tier"])
	assert.Equal(t, testAnnotationValue, projectedVolume.Data["annotation"])
}

func TestRemoteExecutionHandleProjectedSourceDownwardAPIResourceFieldRef(t *testing.T) {
	const worker, cpuLimit = "worker", "limits.cpu"
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNamespace},
		Spec: v1.PodSpec{
			InitContainers: []v1.Container{{
				Name: "setup",
				Resources: v1.ResourceRequirements{
					Requests: v1.ResourceList{v1.ResourceCPU: resource.MustParse("250m")},
				},
			}},
			Containers: []v1.Container{{
				Name: worker,
				Resources: v1.ResourceRequirements{
					Limits: v1.ResourceList{
						v1.ResourceCPU:    resource.MustParse("1500m"),
						v1.ResourceMemory: resource.MustParse("2Gi"),
					},
				},
			}},
		},
	}
	source := v1.VolumeProjection{
		DownwardAPI: &v1.DownwardAPIProjection{
			Items: []v1.DownwardAPIVolumeFile{
				{Path: "cpu-limit", ResourceFieldRef: &v1.ResourceFieldSelector{ContainerName: worker, Resource: cpuLimit}},
				{Path: "cpu-limit-milli", ResourceFieldRef: &v1.ResourceFieldSelector{
					ContainerName: worker, Resource: cpuLimit, Divisor: resource.MustParse("1m"),
				}},
				{Path: "mem-limit-mi", ResourceFieldRef: &v1.ResourceFieldSelector{
					ContainerName: worker, Resource: "limits.memory", Divisor: resource.MustParse("1Mi"),
				}},
				{Path: "setup-cpu-request", ResourceFieldRef: &v1.ResourceFieldSelector{
					ContainerName: "setup", Resource: "requests.cpu", Divisor: resource.MustParse("1m"),
				}},
				{Path: "missing-container", ResourceFieldRef: &v1.ResourceFieldSelector{ContainerName: "nope", Resource: cpuLimit}},
				{Path: "bad-resource", ResourceFieldRef: &v1.ResourceFieldSelector{ContainerName: worker, Resource: "cpu"}},
			},
		},
	}
	projectedVolume := &v1.ConfigMap{Data: map[string]string{}}

	err := remoteExecutionHandleProjectedSource(context.Background(), &Provider{}, pod, source, projectedVolume)
	require.NoError(t, err)

	assert.Equal(t, "2", projectedVolume.Data["cpu-limit"])
	assert.Equal(t, "1500", projectedVolume.Data["cpu-limit-milli"])
	assert.Equal(t, "2048", projectedVolume.Data["mem-limit-mi"])
	assert.Equal(t, "250", projectedVolume.Data["setup-cpu-request"])
	assert.NotContains(t, projectedVolume.Data, "missing-container")
	assert.NotContains(t, projectedVolume.Data, "bad-resource")
}

func TestRemoteExecutionHandleVolumesDownwardAPI(t *testing.T) {
	ctx := context.Background()
	namespace := testNamespace
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testPodName,
			Namespace:   namespace,
			UID:         "uid-1234",
			Labels:      map[string]string{testAppName: "demo"},
			Annotations: map[string]string{"a": "b"},
		},
		Spec: v1.PodSpec{
			Volumes: []v1.Volume{
				{
					Name: "podinfo",
					VolumeSource: v1.VolumeSource{
						DownwardAPI: &v1.DownwardAPIVolumeSource{
							Items: []v1.DownwardAPIVolumeFile{
								{Path: testPodNamePath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataName}},
								{Path: testLabelsPath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataLabels}},
								{Path: testAnnotationsPath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataAnnotations}},
							},
						},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(pod.DeepCopy())
	p := &Provider{
		clientSet: fakeClient,
		notifier:  func(*v1.Pod) {},
	}
	req := &types.PodCreateRequests{}

	err := remoteExecutionHandleVolumes(ctx, p, pod, req)
	require.NoError(t, err)
	require.Len(t, req.ProjectedVolumeMaps, 1)
	assert.Equal(t, "podinfo", req.ProjectedVolumeMaps[0].Name)
	assert.Equal(t, testPodName, req.ProjectedVolumeMaps[0].Data[testPodNamePath])
	assert.Equal(t, "app=\"demo\"\n", req.ProjectedVolumeMaps[0].Data[testLabelsPath])
	assert.Equal(t, "a=\"b\"\n", req.ProjectedVolumeMaps[0].Data[testAnnotationsPath])
	require.Len(t, pod.Spec.Volumes, 1)
	require.NotNil(t, pod.Spec.Volumes[0].Projected)
	assert.Nil(t, pod.Spec.Volumes[0].DownwardAPI)
	require.Len(t, pod.Spec.Volumes[0].Projected.Sources, 1)
	require.NotNil(t, pod.Spec.Volumes[0].Projected.Sources[0].DownwardAPI)
	assert.Equal(t, pod.Spec.Volumes[0].Projected.Sources[0].DownwardAPI.Items, []v1.DownwardAPIVolumeFile{
		{Path: testPodNamePath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataName}},
		{Path: testLabelsPath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataLabels}},
		{Path: testAnnotationsPath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataAnnotations}},
	})
}

func TestRemoteExecutionHandleVolumesProjectedSecret(t *testing.T) {
	const testSecretName = "db-credentials"
	ctx := context.Background()
	namespace := testNamespace
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
		},
		Spec: v1.PodSpec{
			Volumes: []v1.Volume{
				{
					Name: "bundle",
					VolumeSource: v1.VolumeSource{
						Projected: &v1.ProjectedVolumeSource{
							Sources: []v1.VolumeProjection{
								{
									ConfigMap: &v1.ConfigMapProjection{
										LocalObjectReference: v1.LocalObjectReference{Name: testConfigMapName},
									},
								},
								{
									Secret: &v1.SecretProjection{
										LocalObjectReference: v1.LocalObjectReference{Name: testSecretName},
										Items:                []v1.KeyToPath{{Key: testConfigKey2, Path: "db/password"}},
									},
								},
								{
									DownwardAPI: &v1.DownwardAPIProjection{
										Items: []v1.DownwardAPIVolumeFile{
											{Path: testPodNamePath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataName}},
										},
									},
								},
							},
						},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(
		pod.DeepCopy(),
		&v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: testConfigMapName, Namespace: namespace},
			Data:       map[string]string{testConfigKey1: testConfigValue1},
		},
		&v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: testSecretName, Namespace: namespace},
			Data:       map[string][]byte{testConfigKey1: []byte("admin"), testConfigKey2: []byte("s3cr3t")},
		},
	)
	p := &Provider{
		clientSet: fakeClient,
		notifier:  func(*v1.Pod) {},
	}
	req := &types.PodCreateRequests{}

	err := remoteExecutionHandleVolumes(ctx, p, pod, req)
	require.NoError(t, err)
	require.Len(t, req.ProjectedVolumeMaps, 1)
	assert.Equal(t, "bundle", req.ProjectedVolumeMaps[0].Name)
	assert.Equal(t, map[string]string{
		testConfigKey1:  testConfigValue1,
		"db/password":   "s3cr3t",
		testPodNamePath: testPodName,
	}, req.ProjectedVolumeMaps[0].Data)
}

func TestRemoteExecutionHandleVolumesDownwardAPIDisabledProjectedVolumes(t *testing.T) {
	ctx := context.Background()
	namespace := testNamespace
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
		},
		Spec: v1.PodSpec{
			Volumes: []v1.Volume{
				{
					Name: "podinfo",
					VolumeSource: v1.VolumeSource{
						DownwardAPI: &v1.DownwardAPIVolumeSource{
							Items: []v1.DownwardAPIVolumeFile{
								{Path: testPodNamePath, FieldRef: &v1.ObjectFieldSelector{FieldPath: testFieldPathMetadataName}},
							},
						},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(pod.DeepCopy())
	p := &Provider{
		clientSet: fakeClient,
		notifier:  func(*v1.Pod) {},
		config: Config{
			DisableProjectedVolumes: true,
		},
	}
	req := &types.PodCreateRequests{}

	err := remoteExecutionHandleVolumes(ctx, p, pod, req)
	require.NoError(t, err)
	assert.Empty(t, req.ProjectedVolumeMaps)
	require.Len(t, pod.Spec.Volumes, 1)
	require.NotNil(t, pod.Spec.Volumes[0].DownwardAPI)
	assert.Nil(t, pod.Spec.Volumes[0].Projected)
}

func TestRemoteExecutionHandleVolumesOptionalMissing(t *testing.T) {
	const (
		missingConfigMap = "missing-config"
		missingSecret    = "missing-secret"
	)
	ctx := context.Background()
	namespace := testNamespace
	optional := true
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
		},
		Spec: v1.PodSpec{
			Volumes: []v1.Volume{
				{
					Name: "config",
					VolumeSource: v1.VolumeSource{
						ConfigMap: &v1.ConfigMapVolumeSource{
							LocalObjectReference: v1.LocalObjectReference{Name: missingConfigMap},
							Optional:             &optional,
						},
					},
				},
				{
					Name: "secret",
					VolumeSource: v1.VolumeSource{
						Secret: &v1.SecretVolumeSource{
							SecretName: missingSecret,
							Optional:   &optional,
						},
					},
				},
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(pod.DeepCopy())
	p := &Provider{
		clientSet: fakeClient,
		notifier:  func(*v1.Pod) {},
	}
	req := &types.PodCreateRequests{}

	// Without the optional handling this waits five minutes for the objects to appear.
	err := remoteExecutionHandleVolumes(ctx, p, pod, req)
	require.NoError(t, err)
	assert.Equal(t, v1.PodPending, pod.Status.Phase)
	require.Len(t, req.ConfigMaps, 1)
	assert.Equal(t, missingConfigMap, req.ConfigMaps[0].Name)
	assert.Equal(t, namespace, req.ConfigMaps[0].Namespace)
	assert.Empty(t, req.ConfigMaps[0].Data)
	require.Len(t, req.Secrets, 1)
	assert.Equal(t, missingSecret, req.Secrets[0].Name)
	assert.Equal(t, namespace, req.Secrets[0].Namespace)
	assert.Empty(t, req.Secrets[0].Data)
}

func TestResolveEnvFromRefs(t *testing.T) {
	ctx := context.Background()
	namespace := testNamespace

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
		},
	}

	container := &v1.Container{
		Name: deleteTestContainer,
		Env: []v1.EnvVar{
			{Name: testLogLevelEnv, Value: "info"},
		},
		EnvFrom: []v1.EnvFromSource{
			{
				ConfigMapRef: &v1.ConfigMapEnvSource{
					LocalObjectReference: v1.LocalObjectReference{Name: "app-config"},
				},
			},
			{
				SecretRef: &v1.SecretEnvSource{
					LocalObjectReference: v1.LocalObjectReference{Name: "aws-credentials"},
				},
				Prefix: "AWS_",
			},
		},
	}

	fakeClient := fake.NewSimpleClientset(
		&v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: "app-config", Namespace: namespace},
			Data: map[string]string{
				testLogLevelEnv: "debug",
				"DATABASE":      "postgresql",
			},
		},
		&v1.Secret{
			ObjectMeta: metav1.ObjectMeta{Name: "aws-credentials", Namespace: namespace},
			Data: map[string][]byte{
				"ACCESS_KEY_ID": []byte("AKIA"),
			},
		},
	)

	p := &Provider{
		clientSet: fakeClient,
	}

	resolveEnvFromRefs(ctx, p, pod, container)

	assert.Empty(t, container.EnvFrom)
	assert.Contains(t, container.Env, v1.EnvVar{Name: testLogLevelEnv, Value: "info"})
	assert.Contains(t, container.Env, v1.EnvVar{Name: "DATABASE", Value: "postgresql"})
	assert.Contains(t, container.Env, v1.EnvVar{Name: "AWS_ACCESS_KEY_ID", Value: "AKIA"})
}

func TestResolveEnvRefsFieldRef(t *testing.T) {
	const (
		podUID   = "uid-env"
		appLabel = "frontend"
		team     = "hpc"
		nodeName = "vk-node"
		account  = "runner"
		podIP    = "10.42.0.16"
		hostIP   = "172.18.0.21"
	)
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        testPodName,
			Namespace:   testNamespace,
			UID:         podUID,
			Labels:      map[string]string{testAppName: appLabel},
			Annotations: map[string]string{"team": team},
		},
		Spec: v1.PodSpec{
			NodeName:           nodeName,
			ServiceAccountName: account,
		},
		Status: v1.PodStatus{
			PodIP:  podIP,
			HostIP: hostIP,
		},
	}

	fieldRef := func(name, fieldPath string) v1.EnvVar {
		return v1.EnvVar{
			Name:      name,
			ValueFrom: &v1.EnvVarSource{FieldRef: &v1.ObjectFieldSelector{FieldPath: fieldPath}},
		}
	}
	container := &v1.Container{
		Name: deleteTestContainer,
		Env: []v1.EnvVar{
			fieldRef("POD_NAME", testFieldPathMetadataName),
			fieldRef("POD_NAMESPACE", "metadata.namespace"),
			fieldRef("POD_UID", "metadata.uid"),
			fieldRef("APP", "metadata.labels['app']"),
			fieldRef("TEAM", "metadata.annotations['team']"),
			fieldRef("MISSING_ANNOTATION", "metadata.annotations['absent']"),
			fieldRef("NODE_NAME", "spec.nodeName"),
			fieldRef("SERVICE_ACCOUNT", "spec.serviceAccountName"),
			fieldRef("POD_IP", "status.podIP"),
			fieldRef("POD_IPS", "status.podIPs"),
			fieldRef("HOST_IP", "status.hostIP"),
			fieldRef("HOST_IPS", "status.hostIPs"),
			fieldRef("UNSUPPORTED", "spec.unsupported"),
		},
	}

	resolveEnvRefs(context.Background(), &Provider{}, pod, container)

	expected := map[string]string{
		"POD_NAME":           testPodName,
		"POD_NAMESPACE":      testNamespace,
		"POD_UID":            podUID,
		"APP":                appLabel,
		"TEAM":               team,
		"MISSING_ANNOTATION": "",
		"NODE_NAME":          nodeName,
		"SERVICE_ACCOUNT":    account,
		"POD_IP":             podIP,
		"POD_IPS":            podIP,
		"HOST_IP":            hostIP,
		"HOST_IPS":           hostIP,
	}
	for _, env := range container.Env {
		if env.Name == "UNSUPPORTED" {
			assert.NotNil(t, env.ValueFrom, "an unsupported field path is left unresolved")
			continue
		}
		assert.Nil(t, env.ValueFrom, env.Name)
		assert.Equal(t, expected[env.Name], env.Value, env.Name)
	}
}

func TestResolveEnvRefsResourceFieldRef(t *testing.T) {
	const (
		sidecarName = "sidecar"
		initName    = "setup"
	)
	resourceFieldRef := func(name, containerName, resourceName, divisor string) v1.EnvVar {
		selector := &v1.ResourceFieldSelector{ContainerName: containerName, Resource: resourceName}
		if divisor != "" {
			selector.Divisor = resource.MustParse(divisor)
		}
		return v1.EnvVar{Name: name, ValueFrom: &v1.EnvVarSource{ResourceFieldRef: selector}}
	}
	resources := func(cpuRequest, cpuLimit, memoryRequest, memoryLimit string) v1.ResourceRequirements {
		return v1.ResourceRequirements{
			Requests: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse(cpuRequest),
				v1.ResourceMemory: resource.MustParse(memoryRequest),
			},
			Limits: v1.ResourceList{
				v1.ResourceCPU:    resource.MustParse(cpuLimit),
				v1.ResourceMemory: resource.MustParse(memoryLimit),
			},
		}
	}
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNamespace},
		Spec: v1.PodSpec{
			InitContainers: []v1.Container{
				{
					Name:      initName,
					Resources: resources("100m", "1500m", "64Mi", "128Mi"),
					Env: []v1.EnvVar{
						resourceFieldRef("INIT_CPU_LIMIT", "", "limits.cpu", ""),
						resourceFieldRef("INIT_MEMORY_LIMIT_MI", "", "limits.memory", "1Mi"),
					},
				},
			},
			Containers: []v1.Container{
				{
					Name:      deleteTestContainer,
					Resources: resources("250m", "2", "1Gi", "4Gi"),
					Env: []v1.EnvVar{
						resourceFieldRef("CPU_REQUEST", "", "requests.cpu", ""),
						resourceFieldRef("CPU_REQUEST_MILLI", "", "requests.cpu", "1m"),
						resourceFieldRef("CPU_LIMIT", "", "limits.cpu", ""),
						resourceFieldRef("MEMORY_REQUEST", "", "requests.memory", ""),
						resourceFieldRef("MEMORY_LIMIT_MI", "", "limits.memory", "1Mi"),
						resourceFieldRef("MEMORY_LIMIT_GI", "", "limits.memory", "1Gi"),
						resourceFieldRef("SIDECAR_MEMORY_LIMIT_MI", sidecarName, "limits.memory", "1Mi"),
						resourceFieldRef("INIT_CPU_REQUEST_MILLI", initName, "requests.cpu", "1m"),
						resourceFieldRef("UNKNOWN_CONTAINER", "absent", "limits.cpu", ""),
					},
				},
				{
					Name:      sidecarName,
					Resources: resources("50m", "100m", "100Mi", "300Mi"),
				},
			},
		},
	}

	for i := range pod.Spec.InitContainers {
		resolveEnvRefs(context.Background(), &Provider{}, pod, &pod.Spec.InitContainers[i])
	}
	for i := range pod.Spec.Containers {
		resolveEnvRefs(context.Background(), &Provider{}, pod, &pod.Spec.Containers[i])
	}

	// The values the kubelet sets for the same pod.
	expected := map[string]string{
		"INIT_CPU_LIMIT":          "2",
		"INIT_MEMORY_LIMIT_MI":    "128",
		"CPU_REQUEST":             "1",
		"CPU_REQUEST_MILLI":       "250",
		"CPU_LIMIT":               "2",
		"MEMORY_REQUEST":          "1073741824",
		"MEMORY_LIMIT_MI":         "4096",
		"MEMORY_LIMIT_GI":         "4",
		"SIDECAR_MEMORY_LIMIT_MI": "300",
		"INIT_CPU_REQUEST_MILLI":  "100",
	}
	allEnv := append(append([]v1.EnvVar{}, pod.Spec.InitContainers[0].Env...), pod.Spec.Containers[0].Env...)
	for _, env := range allEnv {
		if env.Name == "UNKNOWN_CONTAINER" {
			assert.NotNil(t, env.ValueFrom, "a reference to an unknown container is left unresolved")
			continue
		}
		assert.Nil(t, env.ValueFrom, env.Name)
		assert.Equal(t, expected[env.Name], env.Value, env.Name)
	}
}

func TestResolveEnvFromRefsOptionalMissingSecret(t *testing.T) {
	ctx := context.Background()
	namespace := testNamespace

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: namespace,
		},
	}

	optional := true
	container := &v1.Container{
		Name: deleteTestContainer,
		EnvFrom: []v1.EnvFromSource{
			{
				SecretRef: &v1.SecretEnvSource{
					LocalObjectReference: v1.LocalObjectReference{Name: "missing-secret"},
					Optional:             &optional,
				},
			},
		},
	}

	p := &Provider{
		clientSet: fake.NewSimpleClientset(),
	}

	resolveEnvFromRefs(ctx, p, pod, container)

	assert.Empty(t, container.Env)
	assert.Empty(t, container.EnvFrom)
}

// The health loop asks PingInterLink for the code the API answered and treats
// anything outside 2xx as unhealthy, so the code it reports has to be the real
// one: a plugin answering 202 is healthy, a 503 is not.
func TestPingInterLinkReportsAnySuccessfulStatus(t *testing.T) {
	tests := []struct {
		status      int
		wantOK      bool
		wantCode    int
		wantHealthy bool
	}{
		{http.StatusOK, true, http.StatusOK, true},
		{http.StatusAccepted, true, http.StatusAccepted, true},
		{http.StatusNoContent, true, http.StatusNoContent, true},
		{http.StatusServiceUnavailable, false, -1, false},
	}

	for _, tc := range tests {
		t.Run(http.StatusText(tc.status), func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}))
			defer server.Close()

			host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
			require.NoError(t, err)

			ok, code, _, err := PingInterLink(context.Background(), Config{
				InterlinkURL:  "http://" + host,
				InterlinkPort: port,
			})
			require.NoError(t, err)
			assert.Equal(t, tc.wantOK, ok)
			assert.Equal(t, tc.wantCode, code)
			// The condition the health loop applies to that code.
			assert.Equal(t, tc.wantHealthy, types.IsSuccessStatus(code))
		})
	}
}

// Accepting any 2xx must not accept a successful answer with no payload: the
// create response carries the job identifier and RemoteExecution unmarshals it
// immediately, so an empty body has to fail at this boundary with a message
// that says what was missing.
func TestCreateAndStatusRequestsRejectAnEmptySuccessfulBody(t *testing.T) {
	serve := func(t *testing.T, status int, body string) Config {
		t.Helper()
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if _, err := io.Copy(io.Discard, r.Body); err != nil {
				t.Errorf("draining the request body failed: %v", err)
			}
			w.WriteHeader(status)
			if body != "" {
				if _, err := io.WriteString(w, body); err != nil {
					t.Errorf("writing the test response failed: %v", err)
				}
			}
		}))
		t.Cleanup(server.Close)

		host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
		require.NoError(t, err)
		return Config{InterlinkURL: "http://" + host, InterlinkPort: port}
	}

	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNamespace, UID: "uid"}}

	t.Run("create rejects an empty 204", func(t *testing.T) {
		_, err := createRequest(context.Background(), serve(t, http.StatusNoContent, ""), types.PodCreateRequests{Pod: *pod}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty body")
	})

	t.Run("create accepts a 201 with a payload", func(t *testing.T) {
		got, err := createRequest(context.Background(), serve(t, http.StatusCreated, `{"PodUID":"uid"}`), types.PodCreateRequests{Pod: *pod}, "")
		require.NoError(t, err)
		assert.JSONEq(t, `{"PodUID":"uid"}`, string(got))
	})

	t.Run("status rejects an empty 200", func(t *testing.T) {
		_, err := statusRequest(context.Background(), serve(t, http.StatusOK, ""), []*v1.Pod{pod}, "")
		require.Error(t, err)
		assert.Contains(t, err.Error(), "empty body")
	})
}

func TestRemoteExecutionHandleVolumesPodDeletedBeforeCreation(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:      testPodName,
			Namespace: testNamespace,
		},
	}
	p := &Provider{
		clientSet: fake.NewSimpleClientset(),
		notifier:  func(*v1.Pod) {},
	}

	err := remoteExecutionHandleVolumes(t.Context(), p, pod, &types.PodCreateRequests{})
	assert.ErrorIs(t, err, errPodDeletedBeforeCreation)
}

func TestRemoteExecutionHandleVolumesWaitingForConfigMap(t *testing.T) {
	volumeRetryInterval = 10 * time.Millisecond
	t.Cleanup(func() { volumeRetryInterval = 2 * time.Second })

	newPod := func() *v1.Pod {
		return &v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      testPodName,
				Namespace: testNamespace,
				UID:       "uid-waiting-for-volumes",
			},
			Spec: v1.PodSpec{
				Volumes: []v1.Volume{
					{
						Name: "config",
						VolumeSource: v1.VolumeSource{
							ConfigMap: &v1.ConfigMapVolumeSource{
								LocalObjectReference: v1.LocalObjectReference{Name: testConfigMapName},
							},
						},
					},
				},
			},
		}
	}
	newProvider := func(pod *v1.Pod) *Provider {
		return &Provider{
			clientSet: fake.NewSimpleClientset(pod.DeepCopy()),
			notifier:  func(*v1.Pod) {},
			pods:      map[string]*v1.Pod{string(pod.UID): pod},
		}
	}

	t.Run("submits the volume once it shows up", func(t *testing.T) {
		pod := newPod()
		p := newProvider(pod)
		req := &types.PodCreateRequests{}

		done := make(chan error, 1)
		go func() { done <- remoteExecutionHandleVolumes(t.Context(), p, pod.DeepCopy(), req) }()
		time.Sleep(50 * time.Millisecond)
		_, err := p.clientSet.CoreV1().ConfigMaps(testNamespace).Create(t.Context(), &v1.ConfigMap{
			ObjectMeta: metav1.ObjectMeta{Name: testConfigMapName, Namespace: testNamespace},
		}, metav1.CreateOptions{})
		require.NoError(t, err)

		select {
		case err := <-done:
			require.NoError(t, err)
			require.Len(t, req.ConfigMaps, 1)
			assert.Equal(t, testConfigMapName, req.ConfigMaps[0].Name)
		case <-time.After(2 * time.Second):
			t.Fatal("still waiting for a ConfigMap that exists")
		}
	})

	t.Run("stops when the pod is deleted while waiting", func(t *testing.T) {
		pod := newPod()
		p := newProvider(pod)
		req := &types.PodCreateRequests{}

		done := make(chan error, 1)
		go func() { done <- remoteExecutionHandleVolumes(t.Context(), p, pod.DeepCopy(), req) }()
		time.Sleep(50 * time.Millisecond)
		p.podsMu.Lock()
		delete(p.pods, string(pod.UID))
		p.podsMu.Unlock()

		select {
		case err := <-done:
			assert.ErrorIs(t, err, errPodDeletedBeforeCreation)
			assert.Empty(t, req.ConfigMaps)
		case <-time.After(2 * time.Second):
			t.Fatal("still waiting for the volumes of a deleted pod")
		}
	})

	t.Run("stops when a failed remote deletion leaves the pod tracked", func(t *testing.T) {
		pod := newPod()
		p := newProvider(pod)
		req := &types.PodCreateRequests{}

		done := make(chan error, 1)
		go func() { done <- remoteExecutionHandleVolumes(t.Context(), p, pod.DeepCopy(), req) }()
		time.Sleep(50 * time.Millisecond)
		p.markDeletePending(pod)

		select {
		case err := <-done:
			assert.ErrorIs(t, err, errPodDeletedBeforeCreation)
			assert.Empty(t, req.ConfigMaps)
		case <-time.After(2 * time.Second):
			t.Fatal("still waiting for the volumes of a pod whose deletion is pending")
		}
	})
}

// The KUBERNETES_* vars the VK adds must not override what the pod sets itself,
// either directly in env or through envFrom, the same precedence the kubelet uses.
// See issue #652.
func TestRemoteExecutionKeepsContainerServiceEnv(t *testing.T) {
	const (
		ownHost    = "10.0.0.1"
		fromCMPort = "8443"
		podUID     = "svc-env-uid"
	)

	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: testPodName, Namespace: testNamespace, UID: podUID},
		Spec: v1.PodSpec{
			Containers: []v1.Container{{
				Name: "main",
				Env:  []v1.EnvVar{{Name: "KUBERNETES_SERVICE_HOST", Value: ownHost}},
				EnvFrom: []v1.EnvFromSource{{
					ConfigMapRef: &v1.ConfigMapEnvSource{
						LocalObjectReference: v1.LocalObjectReference{Name: "api"},
					},
				}},
			}},
		},
	}

	var sent types.PodCreateRequests
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&sent); err != nil {
			t.Errorf("decoding the create request failed: %v", err)
		}
		if _, err := io.WriteString(w, `{"PodUID":"`+podUID+`","PodJID":"1"}`); err != nil {
			t.Errorf("writing the test response failed: %v", err)
		}
	}))
	defer server.Close()

	host, port, err := net.SplitHostPort(strings.TrimPrefix(server.URL, "http://"))
	require.NoError(t, err)

	p := &Provider{
		clientSet: fake.NewSimpleClientset(
			pod.DeepCopy(),
			&v1.ConfigMap{
				ObjectMeta: metav1.ObjectMeta{Name: "api", Namespace: testNamespace},
				Data:       map[string]string{"KUBERNETES_SERVICE_PORT": fromCMPort},
			},
		),
		notifier: func(*v1.Pod) {},
	}
	config := Config{
		InterlinkURL:      "http://" + host,
		InterlinkPort:     port,
		KubernetesAPIAddr: "192.168.1.10",
		KubernetesAPIPort: "6443",
	}

	require.NoError(t, RemoteExecution(context.Background(), config, p, pod, CREATE))
	require.Len(t, sent.Pod.Spec.Containers, 1)

	values := map[string][]string{}
	for _, e := range sent.Pod.Spec.Containers[0].Env {
		values[e.Name] = append(values[e.Name], e.Value)
	}
	assert.Equal(t, []string{ownHost}, values["KUBERNETES_SERVICE_HOST"])
	assert.Equal(t, []string{fromCMPort}, values["KUBERNETES_SERVICE_PORT"])
	// Names the pod doesn't set are still added.
	assert.Equal(t, []string{"tcp://192.168.1.10:6443"}, values["KUBERNETES_PORT"])
}
