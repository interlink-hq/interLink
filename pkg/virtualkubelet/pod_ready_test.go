package virtualkubelet

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	types "github.com/interlink-hq/interlink/pkg/interlink"
)

func TestRunningContainerKeepsPodPhase(t *testing.T) {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: jobPodName},
		Spec:       v1.PodSpec{Containers: []v1.Container{{Name: deleteTestContainer}}},
		Status: v1.PodStatus{
			Phase:             v1.PodRunning,
			ContainerStatuses: []v1.ContainerStatus{{Name: deleteTestContainer}},
		},
	}
	remote := types.PodStatus{PodName: pod.Name, Containers: []v1.ContainerStatus{{
		Name: deleteTestContainer, State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
	}}}

	_, _, _, running := handleContainersUpdate(t.Context(), remote, pod, false, false, 0, 0)

	assert.True(t, running)
	assert.Equal(t, v1.PodRunning, pod.Status.Phase, "a running container must not change the pod phase")
	assert.True(t, pod.Status.ContainerStatuses[0].Ready)
}

func TestSetPodReadyConditionUpdatesInPlace(t *testing.T) {
	pod := &v1.Pod{Status: v1.PodStatus{Conditions: []v1.PodCondition{
		{Type: v1.PodScheduled, Status: v1.ConditionTrue},
		{Type: v1.PodInitialized, Status: v1.ConditionTrue},
		{Type: v1.PodReady, Status: v1.ConditionTrue},
	}}}

	setPodReadyCondition(pod, v1.ConditionFalse)

	ready := 0
	for _, condition := range pod.Status.Conditions {
		if condition.Type == v1.PodReady {
			ready++
			assert.Equal(t, v1.ConditionFalse, condition.Status)
		}
	}
	require.Equal(t, 1, ready, "the pod must have a single Ready condition")
	assert.Len(t, pod.Status.Conditions, 3, "the other conditions must be kept")
}

func TestSetPodReadyConditionAddsMissingCondition(t *testing.T) {
	pod := &v1.Pod{Status: v1.PodStatus{Conditions: []v1.PodCondition{
		{Type: v1.PodScheduled, Status: v1.ConditionTrue},
	}}}

	setPodReadyCondition(pod, v1.ConditionTrue)

	require.Len(t, pod.Status.Conditions, 2)
	assert.Equal(t, v1.PodReady, pod.Status.Conditions[1].Type)
	assert.Equal(t, v1.ConditionTrue, pod.Status.Conditions[1].Status)
}
