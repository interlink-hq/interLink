package virtualkubelet

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	types "github.com/interlink-hq/interlink/pkg/interlink"
)

// jobPodName names the pod in tests that only need some pod name.
const jobPodName = "job"

func TestHandleContainersUpdateAppendsStatusesAtTheirOwnIndex(t *testing.T) {
	// The pod has no container statuses yet, so every remote status is appended.
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: jobPodName},
		Spec:       v1.PodSpec{Containers: []v1.Container{{Name: "first"}, {Name: "second"}}},
	}
	remote := types.PodStatus{PodName: pod.Name, Containers: []v1.ContainerStatus{
		{Name: "first", State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}},
		{Name: "second", State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 1}}},
	}}

	var terminated int
	var errored bool
	require.NotPanics(t, func() {
		terminated, errored, _, _ = handleContainersUpdate(t.Context(), remote, pod, false, false, 0, 0)
	})

	require.Len(t, pod.Status.ContainerStatuses, 2)
	assert.Equal(t, 1, terminated)
	assert.True(t, errored)

	first := pod.Status.ContainerStatuses[0]
	assert.Equal(t, "first", first.Name)
	assert.NotNil(t, first.State.Running)
	assert.Nil(t, first.State.Terminated)
	assert.True(t, first.Ready)

	second := pod.Status.ContainerStatuses[1]
	assert.Equal(t, "second", second.Name)
	require.NotNil(t, second.State.Terminated)
	assert.Equal(t, "Error: 1", second.State.Terminated.Reason)
	assert.False(t, second.Ready)
}
