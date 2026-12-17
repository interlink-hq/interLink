package virtualkubelet

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/util/validation"
	"k8s.io/client-go/kubernetes/fake"
)

const (
	testPathPrefix             = "path-prefix"
	testNamespaceDefault       = "default"
	testShadowSameNsAnnotation = "interlink.eu/shadow-same-ns"
)

func TestIsMeshNetworkingDisabled(t *testing.T) {
	t.Run("nil pod", func(t *testing.T) {
		assert.False(t, isMeshNetworkingDisabled(nil))
	})

	tests := []struct {
		name        string
		annotations map[string]string
		expected    bool
	}{
		{
			name:     "missing annotation",
			expected: false,
		},
		{
			name:        "disabled",
			annotations: map[string]string{annMeshNetworkDisabled: testMeshDisabledValue},
			expected:    true,
		},
		{
			name:        "disabled case insensitive",
			annotations: map[string]string{annMeshNetworkDisabled: " DISABLED "},
			expected:    true,
		},
		{
			name:        "not disabled",
			annotations: map[string]string{annMeshNetworkDisabled: "enabled"},
			expected:    false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			pod := &v1.Pod{}
			if tt.annotations != nil {
				pod.Annotations = tt.annotations
			}
			assert.Equal(t, tt.expected, isMeshNetworkingDisabled(pod))
		})
	}
}

func TestExecuteShadowTemplateIngressTLS(t *testing.T) {
	p := &Provider{}
	manifest, err := p.executeShadowTemplate(t.Context(), ShadowTemplateData{
		Name:                 testPodDefaultName,
		Namespace:            "default-shadow",
		RandomPassword:       testPathPrefix,
		WildcardDNS:          "tunnel.example.com",
		IngressTLS:           true,
		IngressClusterIssuer: "lets-issuer",
	})

	assert.NoError(t, err)
	assert.Contains(t, manifest, "cert-manager.io/cluster-issuer: lets-issuer")
	assert.Contains(t, manifest, "- pod-default-default-shadow.tunnel.example.com")
	assert.Contains(t, manifest, "host: pod-default-default-shadow.tunnel.example.com")
	assert.NotContains(t, manifest, "host: ws-pod-default.tunnel.example.com")
	assert.Equal(t, 1, strings.Count(manifest, "secretName: pod-default-tls"))
}

func TestExecuteShadowTemplateFullMeshSelectsWireGuardTemplate(t *testing.T) {
	p := &Provider{}
	manifest, err := p.executeShadowTemplate(t.Context(), ShadowTemplateData{
		Name:            testPodDefaultName,
		Namespace:       "default-shadow",
		RandomPassword:  testPathPrefix,
		WildcardDNS:     "tunnel.example.com",
		FullMesh:        true,
		WGPrivateKey:    "server-private-key",
		ClientPublicKey: "client-public-key",
	})

	assert.NoError(t, err)
	assert.Contains(t, manifest, "name: pod-default-wg-config")
	assert.Contains(t, manifest, "name: port-forwarder")
	assert.Contains(t, manifest, "number: 28080")
}

func TestComputeShadowResourceIdentityUsesFinalNamespace(t *testing.T) {
	t.Run("default shadow namespace", func(t *testing.T) {
		identity, err := computeShadowResourceIdentity(&v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-pod",
				Namespace: testNamespaceDefault,
			},
		})

		assert.NoError(t, err)
		assert.Equal(t, "my-pod-default", identity.Name)
		assert.Equal(t, "default-shadow", identity.Namespace)
	})

	t.Run("same namespace keeps original namespace", func(t *testing.T) {
		identity, err := computeShadowResourceIdentity(&v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "my-pod",
				Namespace: testNamespaceDefault,
				Annotations: map[string]string{
					testShadowSameNsAnnotation: valueTrue,
				},
			},
		})

		assert.NoError(t, err)
		assert.Equal(t, "shadow-my-pod-default", identity.Name)
		assert.Equal(t, testNamespaceDefault, identity.Namespace)
	})
}

func TestComputeShadowResourceNamesKeepsShadowSuffix(t *testing.T) {
	tests := []struct {
		name      string
		podName   string
		namespace string
	}{
		{name: "prefix is another namespace", podName: "worker-0", namespace: "team-alpha-production-workloads-eu"},
		{name: "31-char namespace", podName: strings.Repeat("p", 40), namespace: strings.Repeat("n", 31)},
		{name: "long namespace", podName: "web", namespace: strings.Repeat("n", 60)},
		{name: "suffix would be cut in half", podName: "worker-0", namespace: "ml-training-team-research"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			name, namespace := computeShadowResourceNames(tt.podName, tt.namespace)

			assert.True(t, strings.HasSuffix(namespace, shadowNamespaceSuffix), "shadow namespace %q lost its suffix", namespace)
			assert.NotEqual(t, tt.namespace, namespace)
			assert.LessOrEqual(t, len(name+"-"+namespace), 63)
			assert.Empty(t, validation.IsDNS1123Label(namespace))
			assert.Empty(t, validation.IsDNS1123Label(name))
		})
	}

	t.Run("namespaces sharing a prefix get different shadow namespaces", func(t *testing.T) {
		_, first := computeShadowResourceNames("worker-0", "team-alpha-production-workloads-eu")
		_, second := computeShadowResourceNames("worker-0", "team-alpha-production-workloads-us")

		assert.NotEqual(t, first, second)
	})

	t.Run("short names are unchanged", func(t *testing.T) {
		name, namespace := computeShadowResourceNames("my-pod", testNamespaceDefault)

		assert.Equal(t, "my-pod-default", name)
		assert.Equal(t, "default-shadow", namespace)
	})
}

func TestComputeShadowResourceIdentitySameNamespaceLongNames(t *testing.T) {
	t.Run("long pod name preserves full namespace and stays within 63 chars", func(t *testing.T) {
		// A real, long-lived namespace that must never be truncated in same-namespace
		// mode (resources are created in the pod's actual namespace).
		namespace := strings.Repeat("a", 40)
		podName := strings.Repeat("b", 80)

		identity, err := computeShadowResourceIdentity(&v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      podName,
				Namespace: namespace,
				Annotations: map[string]string{
					testShadowSameNsAnnotation: valueTrue,
				},
			},
		})

		assert.NoError(t, err)
		// The pod's real namespace must be preserved verbatim.
		assert.Equal(t, namespace, identity.Namespace)
		// The ingress host's first DNS label (<name>-<namespace>) must be a valid label.
		label := identity.Name + "-" + identity.Namespace
		assert.LessOrEqual(t, len(label), 63)
		assert.NotEmpty(t, identity.Name)
	})

	t.Run("namespace too long to fit returns a clear error instead of truncating", func(t *testing.T) {
		// With a 62-char namespace, no name + "-" separator can ever fit in a 63-char
		// label, so the identity must error rather than silently truncate the namespace.
		namespace := strings.Repeat("a", 62)

		identity, err := computeShadowResourceIdentity(&v1.Pod{
			ObjectMeta: metav1.ObjectMeta{
				Name:      "web",
				Namespace: namespace,
				Annotations: map[string]string{
					testShadowSameNsAnnotation: valueTrue,
				},
			},
		})

		assert.Error(t, err)
		assert.Contains(t, err.Error(), "exceeds 63 characters")
		assert.Empty(t, identity.Namespace)
	})
}

func TestGenerateFullMeshScriptIncludesRetryAndReadinessLogic(t *testing.T) {
	serverPriv, _, err := generateWGKeypair()
	assert.NoError(t, err)

	p := &Provider{
		config: Config{
			Network: Network{
				IngressTLS: true,
			},
		},
	}

	script, err := p.generateFullMeshScript(t.Context(), &ShadowTemplateData{
		RandomPassword:   testPathPrefix,
		WGPrivateKey:     serverPriv,
		ClientPrivateKey: "client-private-key",
		WGMTU:            1280,
		KeepaliveSecs:    25,
	}, "pod-default-default-shadow.tunnel.example.com", "1234567890abcdef")

	assert.NoError(t, err)
	assert.Contains(t, script, "download_with_retry")
	assert.Contains(t, script, "wait_for_wstunnel_server")
	assert.Contains(t, script, "ensure_wstunnel_running")
	assert.Contains(t, script, "wait_for_wireguard_interface")
	assert.Contains(t, script, `readiness_protocol="https"`)
	assert.Contains(t, script, "$readiness_protocol://pod-default-default-shadow.tunnel.example.com:443/path-prefix")
	assert.Contains(t, script, "wss://pod-default-default-shadow.tunnel.example.com:443")
}

// TestWaitForWstunnelServerTreatsFailedProbesAsFailures runs the rendered readiness gate against a
// curl that can't connect and checks that the gate doesn't pass.
func TestWaitForWstunnelServerTreatsFailedProbesAsFailures(t *testing.T) {
	bash, err := exec.LookPath("bash")
	if err != nil {
		t.Skip("bash is not available")
	}

	serverPriv, _, err := generateWGKeypair()
	require.NoError(t, err)

	p := &Provider{}

	script, err := p.generateFullMeshScript(t.Context(), &ShadowTemplateData{
		RandomPassword:   testPathPrefix,
		WGPrivateKey:     serverPriv,
		ClientPrivateKey: "client-private-key",
		WGMTU:            1280,
		KeepaliveSecs:    25,
	}, "pod-default-default-shadow.tunnel.example.com", "1234567890abcdef")
	require.NoError(t, err)

	start := strings.Index(script, "wait_for_wstunnel_server() {")
	require.NotEqual(t, -1, start)
	end := strings.Index(script[start:], "\n}\n")
	require.NotEqual(t, -1, end)
	function := script[start : start+end+3]

	// curl prints 000 and exits non-zero when it can't connect; sleep is stubbed so the test is fast.
	dir := t.TempDir()
	require.NoError(t, os.WriteFile(filepath.Join(dir, "curl"), []byte("#!/bin/sh\nprintf 000\nexit 7\n"), 0o755)) //nolint:gosec // the stubs have to be executable
	require.NoError(t, os.WriteFile(filepath.Join(dir, "sleep"), []byte("#!/bin/sh\nexit 0\n"), 0o755))            //nolint:gosec // the stubs have to be executable

	cmd := exec.CommandContext(t.Context(), bash, "-c", function+"\nset -euo pipefail\nwait_for_wstunnel_server")
	cmd.Env = append(os.Environ(), "PATH="+dir+":"+os.Getenv("PATH"), "TMPDIR="+dir)
	out, err := cmd.CombinedOutput()

	require.Error(t, err, "the readiness gate passed without a reachable server:\n%s", out)
	assert.Contains(t, string(out), "did not become stable")
	assert.NotContains(t, string(out), "stable 1/3")
}

func TestShouldCreateShadow(t *testing.T) {
	basePod := &v1.Pod{
		Spec: v1.PodSpec{
			Containers: []v1.Container{
				{
					Name: deleteTestContainer,
					Ports: []v1.ContainerPort{
						{ContainerPort: 8080},
					},
				},
			},
		},
	}

	tests := []struct {
		name     string
		network  Network
		pod      *v1.Pod
		expected bool
	}{
		{
			name:     "disabled tunnel",
			network:  Network{EnableTunnel: false},
			pod:      basePod.DeepCopy(),
			expected: false,
		},
		{
			name:     "enabled tunnel with exposed port",
			network:  Network{EnableTunnel: true},
			pod:      basePod.DeepCopy(),
			expected: true,
		},
		{
			name:    "enabled tunnel with extra ports annotation",
			network: Network{EnableTunnel: true},
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"interlink.eu/wstunnel-extra-ports": "9090",
					},
				},
			},
			expected: true,
		},
		{
			name:    "pod vpn annotation disables the shadow",
			network: Network{EnableTunnel: true},
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						"interlink.eu/pod-vpn": valueTrue,
					},
				},
				Spec: basePod.Spec,
			},
			expected: false,
		},
		{
			name:    "mesh disabled annotation still allows port-forward tunnel",
			network: Network{EnableTunnel: true, FullMesh: true},
			pod: &v1.Pod{
				ObjectMeta: metav1.ObjectMeta{
					Annotations: map[string]string{
						annMeshNetworkDisabled: testMeshDisabledValue,
					},
				},
				Spec: basePod.Spec,
			},
			expected: true,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p := &Provider{
				config: Config{
					Network: tt.network,
				},
			}
			assert.Equal(t, tt.expected, p.shouldCreateShadow(tt.pod))
		})
	}
}

func TestCleanupShadowResources(t *testing.T) {
	const (
		name = testPodDefaultName
		ns   = testNamespaceDefault
	)

	// newClient returns a fake client pre-populated with every resource type that a
	// shadow pod can create, including the cert-manager-provisioned <name>-tls secret.
	newClient := func() *fake.Clientset {
		return fake.NewSimpleClientset(
			&appsv1.Deployment{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
			&v1.Service{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
			&networkingv1.Ingress{ObjectMeta: metav1.ObjectMeta{Name: name, Namespace: ns}},
			&v1.ConfigMap{ObjectMeta: metav1.ObjectMeta{Name: name + "-wg-config", Namespace: ns}},
			&v1.Secret{ObjectMeta: metav1.ObjectMeta{Name: name + "-tls", Namespace: ns}},
		)
	}

	t.Run("removes all resources including the TLS secret when IngressTLS is enabled", func(t *testing.T) {
		client := newClient()
		p := &Provider{clientSet: client, config: Config{Network: Network{IngressTLS: true}}}

		p.cleanupShadowResources(t.Context(), shadowResourceIdentity{Name: name, Namespace: ns})

		_, err := client.AppsV1().Deployments(ns).Get(t.Context(), name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "deployment should be deleted")
		_, err = client.CoreV1().Services(ns).Get(t.Context(), name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "service should be deleted")
		_, err = client.NetworkingV1().Ingresses(ns).Get(t.Context(), name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "ingress should be deleted")
		_, err = client.CoreV1().ConfigMaps(ns).Get(t.Context(), name+"-wg-config", metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "configmap should be deleted")
		_, err = client.CoreV1().Secrets(ns).Get(t.Context(), name+"-tls", metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "TLS secret should be deleted")
	})

	t.Run("leaves the TLS secret untouched when IngressTLS is disabled", func(t *testing.T) {
		client := newClient()
		p := &Provider{clientSet: client, config: Config{Network: Network{IngressTLS: false}}}

		p.cleanupShadowResources(t.Context(), shadowResourceIdentity{Name: name, Namespace: ns})

		// Core resources are still removed regardless of TLS...
		_, err := client.AppsV1().Deployments(ns).Get(t.Context(), name, metav1.GetOptions{})
		assert.True(t, apierrors.IsNotFound(err), "deployment should be deleted")
		// ...but the TLS secret is only touched when TLS is enabled (it isn't ours to
		// manage otherwise), so it must remain.
		secret, err := client.CoreV1().Secrets(ns).Get(t.Context(), name+"-tls", metav1.GetOptions{})
		assert.NoError(t, err)
		assert.Equal(t, name+"-tls", secret.Name)
	})
}
