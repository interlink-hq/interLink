package virtualkubelet

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
)

func TestSetTerminatedReasonSkipsContainersWithoutTerminatedState(t *testing.T) {
	statuses := []v1.ContainerStatus{
		{
			Name:  "offloaded",
			State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 1}},
		},
		{
			// A container kept on the cluster isn't reported by the plugin, so it keeps the
			// Waiting state CreatePod gave it.
			Name:  "kept",
			State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: "ContainerCreating"}},
		},
	}

	require.NotPanics(t, func() { setTerminatedReason(statuses, "Error") })

	assert.Equal(t, "Error", statuses[0].State.Terminated.Reason)
	assert.Nil(t, statuses[1].State.Terminated)
	assert.Equal(t, "ContainerCreating", statuses[1].State.Waiting.Reason)
}
