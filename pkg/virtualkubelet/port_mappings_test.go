package virtualkubelet

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
)

func TestExtractPortMappingsKeepsDeclarationOrder(t *testing.T) {
	udp := string(v1.ProtocolUDP)
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Annotations: map[string]string{
			annWSTunnelExtraPorts: "7000:extra, 8080:dup, 7001:stats:udp",
		}},
		Spec: v1.PodSpec{
			InitContainers: []v1.Container{{Ports: []v1.ContainerPort{{ContainerPort: 6000, Name: "boot"}}}},
			Containers: []v1.Container{
				{Ports: []v1.ContainerPort{
					{ContainerPort: 9000, Name: "resolver", Protocol: v1.ProtocolUDP},
					{ContainerPort: 8080, Name: "frontend"},
				}},
				{Ports: []v1.ContainerPort{
					{ContainerPort: 9090, Name: "metrics", Protocol: v1.ProtocolTCP},
					{ContainerPort: 8080, Name: "frontend-again"},
				}},
			},
		},
	}

	want := []PortMapping{
		{Port: 9000, Name: "resolver", Protocol: udp},
		{Port: 8080, Name: "frontend", Protocol: DefaultProtocol},
		{Port: 9090, Name: "metrics", Protocol: DefaultProtocol},
		{Port: 6000, Name: "boot", Protocol: DefaultProtocol},
		{Port: 7000, Name: "extra", Protocol: DefaultProtocol},
		{Port: 7001, Name: "stats", Protocol: udp},
	}

	// Map iteration order is random, so a single call could match by luck.
	for range 20 {
		got := extractPortMappings(pod)
		require.Equal(t, want, got)
		assert.Equal(t, int32(8080), firstTCPPort(got), "the readiness probe must check the first declared TCP port")
	}
}
