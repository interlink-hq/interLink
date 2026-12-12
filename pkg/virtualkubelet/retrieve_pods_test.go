package virtualkubelet

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
)

const otherNodeName = "other-node"

func offloadedPod(namespace, name, node string, withJobID bool) *v1.Pod {
	pod := &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:        name,
			Namespace:   namespace,
			UID:         k8stypes.UID("uid-" + namespace + "-" + name),
			Annotations: map[string]string{},
		},
		Spec: v1.PodSpec{NodeName: node},
	}
	if withJobID {
		pod.Annotations["JobID"] = "job-" + name
	}
	return pod
}

func TestRetrievePodsFromClusterListsOnlyThisNode(t *testing.T) {
	fakeClient := fake.NewClientset(
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: testNamespace}},
		&v1.Namespace{ObjectMeta: metav1.ObjectMeta{Name: "other-ns"}},
		offloadedPod(testNamespace, "a", testNodeName, true),
		offloadedPod("other-ns", "b", testNodeName, true),
		offloadedPod(testNamespace, "no-job", testNodeName, false),
		offloadedPod(testNamespace, "elsewhere", otherNodeName, true),
	)

	var podLists []k8stesting.ListAction
	namespaceLists := 0
	fakeClient.PrependReactor("list", "pods", func(action k8stesting.Action) (bool, runtime.Object, error) {
		podLists = append(podLists, action.(k8stesting.ListAction))
		return false, nil, nil
	})
	fakeClient.PrependReactor("list", "namespaces", func(k8stesting.Action) (bool, runtime.Object, error) {
		namespaceLists++
		return false, nil, nil
	})

	var notified []string
	p := &Provider{
		clientSet: fakeClient,
		nodeName:  testNodeName,
		pods:      map[string]*v1.Pod{},
		notifier:  func(pod *v1.Pod) { notified = append(notified, pod.Name) },
	}

	require.NoError(t, p.RetrievePodsFromCluster(context.Background()))

	// A single cluster-wide list, narrowed to this node by the API server.
	require.Len(t, podLists, 1)
	assert.Equal(t, metav1.NamespaceAll, podLists[0].GetNamespace())
	assert.Equal(t, "spec.nodeName="+testNodeName, podLists[0].GetListRestrictions().Fields.String())
	assert.Zero(t, namespaceLists, "recovering pods must not walk the namespaces")

	assert.ElementsMatch(t, []string{"a", "b"}, notified)
	assert.Len(t, p.pods, 2)
	assert.Contains(t, p.pods, "uid-"+testNamespace+"-a")
	assert.Contains(t, p.pods, "uid-other-ns-b")
}

func TestRetrievePodsFromClusterReturnsListError(t *testing.T) {
	fakeClient := fake.NewClientset(offloadedPod(testNamespace, "a", testNodeName, true))
	listErr := errors.New("forbidden")
	fakeClient.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
		return true, nil, listErr
	})

	p := &Provider{
		clientSet: fakeClient,
		nodeName:  testNodeName,
		pods:      map[string]*v1.Pod{},
		notifier:  func(*v1.Pod) { t.Fatal("no pod should be notified when the list fails") },
	}

	err := p.RetrievePodsFromCluster(context.Background())
	require.ErrorIs(t, err, listErr)
	assert.Empty(t, p.pods)
}
