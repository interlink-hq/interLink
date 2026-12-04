package virtualkubelet

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes/fake"
)

func TestAddReversePreExecKeepsOneCopyAcrossCreates(t *testing.T) {
	const userPreExec = "module load cuda\n"
	pod := &v1.Pod{ObjectMeta: metav1.ObjectMeta{
		Name:        "train",
		Namespace:   reverseTestNamespace,
		Annotations: map[string]string{annPreExec: userPreExec},
	}}
	client := fake.NewSimpleClientset(pod.DeepCopy())
	p := &Provider{clientSet: client}
	rt := reverseTunnelFor(sshConfig())
	setup := reversePreExec(rt, reverseTestNamespace)

	require.NoError(t, p.addReversePreExec(t.Context(), pod.DeepCopy(), rt))

	// A restarted virtual kubelet creates the pod again from the cluster's copy,
	// which already carries the pre-exec written by the first pass.
	for range 3 {
		stored, err := client.CoreV1().Pods(pod.Namespace).Get(t.Context(), pod.Name, metav1.GetOptions{})
		require.NoError(t, err)
		require.NoError(t, p.addReversePreExec(t.Context(), stored, rt))
	}

	stored, err := client.CoreV1().Pods(pod.Namespace).Get(t.Context(), pod.Name, metav1.GetOptions{})
	require.NoError(t, err)
	preExec := stored.Annotations[annPreExec]
	assert.Equal(t, 1, strings.Count(preExec, setup), "the tunnel set-up must be in the pre-exec once")
	assert.True(t, strings.HasSuffix(preExec, userPreExec), "the pod's own pre-exec must run after the set-up")
	assert.Equal(t, 1, strings.Count(preExec, userPreExec))
}

func TestPrependPreExecKeepsEachPart(t *testing.T) {
	pod := &v1.Pod{}

	prependPreExec(pod, "reverse tunnel", "echo tunnel")
	prependPreExec(pod, "mesh", "echo mesh\n")
	prependPreExec(pod, "mesh", "echo mesh again\n")

	preExec := pod.Annotations[annPreExec]
	assert.NotContains(t, preExec, "echo mesh\n", "a new mesh set-up replaces the old one")
	assert.Equal(t, 1, strings.Count(preExec, "echo mesh again\n"))
	assert.Equal(t, 1, strings.Count(preExec, "echo tunnel\n"), "replacing the mesh part must keep the tunnel part")
	assert.Less(t, strings.Index(preExec, "echo mesh again"), strings.Index(preExec, "echo tunnel"))
}
