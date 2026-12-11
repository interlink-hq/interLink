package virtualkubelet

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	types "github.com/interlink-hq/interlink/pkg/interlink"
)

const (
	prepareName = "prepare"
	sidecarName = "proxy"
)

func podWithOffloadedSidecar() *v1.Pod {
	always := v1.ContainerRestartPolicyAlways
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: jobPodName},
		Spec: v1.PodSpec{
			InitContainers: []v1.Container{{Name: prepareName}, {Name: sidecarName, RestartPolicy: &always}},
			Containers:     []v1.Container{{Name: deleteTestContainer}},
		},
	}
}

var (
	runningState = v1.ContainerState{Running: &v1.ContainerStateRunning{}}
	exitedState  = v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 0}}
)

// A running native sidecar is part of the running pod, so the main containers the
// plugin reports as running must show up as running and the pod must leave Pending.
func TestRunningSidecarDoesNotHoldPodInInit(t *testing.T) {
	pod := podWithOffloadedSidecar()
	remote := types.PodStatus{
		PodName: pod.Name,
		InitContainers: []v1.ContainerStatus{
			{Name: prepareName, State: exitedState},
			{Name: sidecarName, State: runningState},
		},
		Containers: []v1.ContainerStatus{{Name: deleteTestContainer, State: runningState}},
	}

	waiting, podInit, errored, _, started := handleInitContainersUpdate(t.Context(), remote, pod, 2)
	assert.False(t, waiting)
	assert.False(t, podInit, "a running sidecar must not keep the pod initializing")
	assert.False(t, errored)
	assert.Equal(t, 2, started)

	_, _, _, podRunning := handleContainersUpdate(t.Context(), remote, pod, waiting, podInit, 2, started)
	assert.True(t, podRunning)
	require.Len(t, pod.Status.ContainerStatuses, 1)
	assert.NotNil(t, pod.Status.ContainerStatuses[0].State.Running)
	assert.Nil(t, pod.Status.ContainerStatuses[0].State.Waiting)
}

// A regular init container that is still running keeps the pod initializing, even
// with a sidecar already up.
func TestRunningRegularInitStillHoldsPod(t *testing.T) {
	pod := podWithOffloadedSidecar()
	remote := types.PodStatus{
		PodName: pod.Name,
		InitContainers: []v1.ContainerStatus{
			{Name: prepareName, State: runningState},
			{Name: sidecarName, State: runningState},
		},
		Containers: []v1.ContainerStatus{{Name: deleteTestContainer, State: runningState}},
	}

	waiting, podInit, _, _, started := handleInitContainersUpdate(t.Context(), remote, pod, 2)
	assert.True(t, podInit)
	assert.Equal(t, 1, started)

	_, _, _, podRunning := handleContainersUpdate(t.Context(), remote, pod, waiting, podInit, 2, started)
	assert.False(t, podRunning)
	require.NotNil(t, pod.Status.ContainerStatuses[0].State.Waiting)
	assert.Equal(t, "Init:1/2", pod.Status.ContainerStatuses[0].State.Waiting.Reason)
}

// A sidecar stopped with a signal after the main containers finish exits non-zero, which
// must not turn a pod whose containers all succeeded into a failed one.
func TestSidecarExitCodeDoesNotFailPod(t *testing.T) {
	pod := podWithOffloadedSidecar()
	remote := types.PodStatus{
		PodName: pod.Name,
		InitContainers: []v1.ContainerStatus{
			{Name: prepareName, State: exitedState},
			{Name: sidecarName, State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 143}}},
		},
		Containers: []v1.ContainerStatus{{Name: deleteTestContainer, State: exitedState}},
	}

	_, _, errored, _, _ := handleInitContainersUpdate(t.Context(), remote, pod, 2)
	assert.False(t, errored)
	require.Len(t, pod.Status.InitContainerStatuses, 2)
	assert.Equal(t, "Error: 143", pod.Status.InitContainerStatuses[1].State.Terminated.Reason)
}

func TestRegularInitExitCodeStillFailsPod(t *testing.T) {
	pod := podWithOffloadedSidecar()
	remote := types.PodStatus{
		PodName: pod.Name,
		InitContainers: []v1.ContainerStatus{
			{Name: prepareName, State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 1}}},
		},
	}

	_, _, errored, reason, _ := handleInitContainersUpdate(t.Context(), remote, pod, 2)
	assert.True(t, errored)
	assert.Equal(t, "Error: 1", reason)
}
