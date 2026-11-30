package virtualkubelet

import (
	"context"
	"errors"
	"io"
	"net/http"
	"sync/atomic"
	"testing"
	"time"

	types "github.com/interlink-hq/interlink/pkg/interlink"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/runtime"
	k8stypes "k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/fake"
	k8stesting "k8s.io/client-go/testing"
	"sigs.k8s.io/yaml"
)

const keptInitName = "stage-in"

// podKeepingInit is an offloaded pod whose first init container stays on the cluster.
func podKeepingInit(policy v1.RestartPolicy) *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: "trainer", Namespace: testNamespaceDefault, UID: k8stypes.UID("uid-kept"),
			Annotations: map[string]string{annDisableOffloadInitContainers: keptInitName},
		},
		Spec: v1.PodSpec{
			RestartPolicy: policy,
			InitContainers: []v1.Container{
				{Name: keptInitName, Image: "rsync"},
				{Name: "warmup", Image: "app"},
			},
			Containers: []v1.Container{{Name: testAppName, Image: "app"}},
		},
	}
}

// shadowOf returns the shadow pod of pod with the given status for the kept init container.
func shadowOf(t *testing.T, pod *v1.Pod, status v1.ContainerStatus) *v1.Pod {
	t.Helper()
	identity, err := computeShadowResourceIdentity(pod)
	require.NoError(t, err)
	status.Name = keptInitName
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name: identity.Name + "-abc", Namespace: identity.Namespace,
			Labels: map[string]string{shadowComponentLabel: identity.Name},
		},
		Status: v1.PodStatus{InitContainerStatuses: []v1.ContainerStatus{status}},
	}
}

func exited(code int32) v1.ContainerStatus {
	return v1.ContainerStatus{State: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: code}}}
}

func keptProvider(client *fake.Clientset, pod *v1.Pod) *Provider {
	return &Provider{
		clientSet: client,
		notifier:  func(*v1.Pod) {},
		pods:      map[string]*v1.Pod{string(pod.UID): pod},
	}
}

func TestHasShadowForKeptContainers(t *testing.T) {
	p := &Provider{config: Config{Network: Network{EnableTunnel: false}}}
	pod := podKeepingInit(v1.RestartPolicyNever)

	assert.True(t, p.hasShadow(pod), "kept containers only run in a shadow, tunnel or not")
	assert.False(t, p.hasTunnelShadow(pod))

	delete(pod.Annotations, annDisableOffloadInitContainers)
	assert.False(t, p.hasShadow(pod), "nothing kept, no ports: no shadow")
}

func TestKeptShadowTemplate(t *testing.T) {
	// A custom tunnel template must not be used for a shadow that has no tunnel.
	p := &Provider{config: Config{Network: Network{WstunnelTemplatePath: "/nonexistent/custom.yaml"}}}
	data := ShadowTemplateData{
		Name: "shadow-trainer", Namespace: testNamespaceDefault, KeptOnly: true,
		PauseImage: p.shadowPauseImage(), PauseName: shadowPauseBaseName,
	}
	out, err := p.executeShadowTemplate(t.Context(), data)
	require.NoError(t, err)
	assert.NotContains(t, out, "kind: Service")

	var obj map[string]any
	require.NoError(t, yaml.Unmarshal([]byte(out), &obj))
	assert.Equal(t, "Deployment", obj["kind"])
	assert.Contains(t, out, "name: "+shadowPauseBaseName+"\n        image: "+defaultShadowPauseImage)
	assert.Contains(t, out, "kubernetes.io/os: linux", "a shadow must never land on the virtual node")

	// Kept regular containers keep the shadow running: no pause container.
	data.LocalContainers = []v1.Container{{Name: shadowPauseBaseName, Image: "sidecar"}}
	out, err = p.executeShadowTemplate(t.Context(), data)
	require.NoError(t, err)
	assert.NotContains(t, out, defaultShadowPauseImage)
}

func TestShadowPauseName(t *testing.T) {
	assert.Equal(t, shadowPauseBaseName, shadowPauseName([]v1.Container{{Name: keptInitName}}))
	assert.Equal(t, "pause-2", shadowPauseName([]v1.Container{{Name: shadowPauseBaseName}, {Name: "pause-1"}}))
}

func TestKeptInitProgress(t *testing.T) {
	kept := []v1.Container{{Name: keptInitName}}
	running := v1.ContainerStatus{State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}}
	retrying := v1.ContainerStatus{
		RestartCount:         1,
		State:                v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}},
		LastTerminationState: v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 3}},
	}
	pod := podKeepingInit(v1.RestartPolicyNever)

	cases := []struct {
		name       string
		status     *v1.ContainerStatus
		done       bool
		failedCode bool
	}{
		{"not started", nil, false, false},
		{"running", &running, false, false},
		{"completed", ptrTo(exited(0)), true, false},
		{"exited non-zero", ptrTo(exited(2)), false, true},
		{"failed and being retried", &retrying, false, true},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			shadow := &v1.Pod{}
			if c.status != nil {
				shadow = shadowOf(t, pod, *c.status)
			}
			state := keptInitProgress(shadow, kept)
			assert.Equal(t, c.done, state.done)
			assert.Equal(t, c.failedCode, state.failed != nil)
		})
	}
}

func ptrTo[T any](v T) *T { return &v }

func TestKeptInitProgressSidecar(t *testing.T) {
	kept := []v1.Container{{Name: keptInitName, RestartPolicy: ptrTo(v1.ContainerRestartPolicyAlways)}}
	pod := podKeepingInit(v1.RestartPolicyNever)
	running := func(started bool) v1.ContainerStatus {
		return v1.ContainerStatus{Started: ptrTo(started), State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}}
	}
	restarted := running(true)
	restarted.RestartCount = 1
	restarted.LastTerminationState = v1.ContainerState{Terminated: &v1.ContainerStateTerminated{ExitCode: 1}}

	state := keptInitProgress(shadowOf(t, pod, running(false)), kept)
	assert.False(t, state.done, "a sidecar that has not started yet")

	state = keptInitProgress(shadowOf(t, pod, running(true)), kept)
	assert.True(t, state.done, "a started sidecar keeps running next to the job")

	state = keptInitProgress(shadowOf(t, pod, restarted), kept)
	assert.True(t, state.done)
	assert.Nil(t, state.failed, "the shadow's kubelet restarts a sidecar, whatever the pod's restartPolicy")
}

func TestWaitForKeptInitContainers(t *testing.T) {
	keptInitPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { keptInitPollInterval = 2 * time.Second })

	t.Run("submits once the kept init container completed, with its status mirrored", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		client := fake.NewSimpleClientset(shadowOf(t, pod, exited(0)))
		p := keptProvider(client, pod)

		require.NoError(t, p.waitForKeptInitContainers(p.trackKeptInitWait(t.Context(), pod), pod))
		require.Len(t, pod.Status.InitContainerStatuses, 1)
		assert.Equal(t, keptInitName, pod.Status.InitContainerStatuses[0].Name)
	})

	t.Run("a failure ends a restartPolicy Never pod without submitting", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		client := fake.NewSimpleClientset(shadowOf(t, pod, exited(2)))
		p := keptProvider(client, pod)

		require.Error(t, p.waitForKeptInitContainers(p.trackKeptInitWait(t.Context(), pod), pod))
		assert.Equal(t, v1.PodFailed, pod.Status.Phase)
		assert.Equal(t, "InitContainerFailed", pod.Status.Reason)
	})

	t.Run("a failure is retried for restartPolicy OnFailure until it succeeds", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyOnFailure)
		shadow := shadowOf(t, pod, exited(2))
		client := fake.NewSimpleClientset(shadow)
		p := keptProvider(client, pod)

		ctx := p.trackKeptInitWait(t.Context(), pod)
		done := make(chan error, 1)
		go func() { done <- p.waitForKeptInitContainers(ctx, pod) }()

		select {
		case err := <-done:
			t.Fatalf("returned while the init container was failing: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		assert.NotEqual(t, v1.PodFailed, pod.Status.Phase)

		shadow.Status.InitContainerStatuses[0] = exited(0)
		shadow.Status.InitContainerStatuses[0].Name = keptInitName
		_, err := client.CoreV1().Pods(shadow.Namespace).UpdateStatus(t.Context(), shadow, metav1.UpdateOptions{})
		require.NoError(t, err)

		select {
		case err := <-done:
			require.NoError(t, err)
		case <-time.After(2 * time.Second):
			t.Fatal("still waiting after the init container succeeded")
		}
	})

	t.Run("stops when the pod is deleted while waiting", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		client := fake.NewSimpleClientset(shadowOf(t, pod, v1.ContainerStatus{
			State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
		}))
		p := keptProvider(client, pod)

		ctx := p.trackKeptInitWait(t.Context(), pod)
		done := make(chan error, 1)
		go func() { done <- p.waitForKeptInitContainers(ctx, pod) }()
		time.Sleep(50 * time.Millisecond)
		p.podsMu.Lock()
		delete(p.pods, string(pod.UID))
		p.podsMu.Unlock()

		select {
		case err := <-done:
			assert.ErrorIs(t, err, errPodGoneWhileInitializing)
		case <-time.After(2 * time.Second):
			t.Fatal("still waiting for a deleted pod")
		}
	})

	t.Run("DeletePod stops the wait, even while the remote deletion fails", func(t *testing.T) {
		var deletes atomic.Int32
		var method, path atomic.Value
		p, _ := newDeleteTestProvider(t, deleteHandler(&deletes, &method, &path, http.StatusInternalServerError))
		pod := podKeepingInit(v1.RestartPolicyNever)
		shadow := shadowOf(t, pod, v1.ContainerStatus{State: v1.ContainerState{Running: &v1.ContainerStateRunning{}}})
		client := fake.NewSimpleClientset(shadow)
		p.clientSet = client
		p.pods = map[string]*v1.Pod{string(pod.UID): pod}

		ctx := p.trackKeptInitWait(t.Context(), pod)
		done := make(chan error, 1)
		go func() { done <- p.waitForKeptInitContainers(ctx, pod) }()
		time.Sleep(50 * time.Millisecond)

		require.Error(t, p.DeletePod(t.Context(), pod))
		require.True(t, podIsTracked(p, string(pod.UID)), "the failed remote deletion keeps the pod tracked")
		// The init container completing now must not submit the pod.
		shadow.Status.InitContainerStatuses[0] = exited(0)
		shadow.Status.InitContainerStatuses[0].Name = keptInitName
		_, err := client.CoreV1().Pods(shadow.Namespace).UpdateStatus(t.Context(), shadow, metav1.UpdateOptions{})
		require.NoError(t, err)

		select {
		case err := <-done:
			assert.ErrorIs(t, err, errPodGoneWhileInitializing)
		case <-time.After(2 * time.Second):
			t.Fatal("still waiting for a pod being deleted")
		}
		assert.Equal(t, "/delete", path.Load())
	})

	// The recreated pod took the shadow over in place: the previous pod's shadow pod,
	// whose kept init container already completed, must not count for this pod.
	t.Run("a shadow pod of the previous pod with the same name does not count", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		previous := shadowOf(t, pod, exited(0))
		previous.Labels[shadowOfLabel] = "uid-previous-generation"
		client := fake.NewSimpleClientset(previous)
		p := keptProvider(client, pod)

		ctx := p.trackKeptInitWait(t.Context(), pod)
		done := make(chan error, 1)
		go func() { done <- p.waitForKeptInitContainers(ctx, pod) }()

		select {
		case err := <-done:
			t.Fatalf("returned on the previous pod's shadow: %v", err)
		case <-time.After(100 * time.Millisecond):
		}
		p.stopKeptInitWait(string(pod.UID))
		<-done
	})

	t.Run("no kept init container: nothing to wait for", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		delete(pod.Annotations, annDisableOffloadInitContainers)
		p := keptProvider(fake.NewSimpleClientset(), pod)
		require.NoError(t, p.waitForKeptInitContainers(t.Context(), pod))
	})
}

func TestDropKeptOnlyVolumes(t *testing.T) {
	const dataVolume = "data"
	pod := podKeepingInit(v1.RestartPolicyNever)
	pod.Spec.InitContainers[0].VolumeMounts = []v1.VolumeMount{{Name: "credentials"}, {Name: dataVolume}}
	pod.Spec.Containers[0].VolumeMounts = []v1.VolumeMount{{Name: dataVolume}}
	pod.Spec.Volumes = []v1.Volume{{Name: "credentials"}, {Name: dataVolume}, {Name: "unused"}}

	offloaded := pod.DeepCopy()
	offloaded.Spec.Containers = getOffloadContainers(pod)
	offloaded.Spec.InitContainers = getOffloadInitContainers(pod)

	var names []string
	for _, v := range dropKeptOnlyVolumes(pod, offloaded) {
		names = append(names, v.Name)
	}
	assert.Equal(t, []string{dataVolume, "unused"}, names,
		"a volume only the kept init container mounts stays on the cluster; shared and unmounted ones are sent as before")
}

// The kept init container's status is already on the pod when the remote side first
// reports an offloaded one, which must be added after it, not written over it.
func TestRemoteInitStatusAppendedAfterKeptOne(t *testing.T) {
	pod := podKeepingInit(v1.RestartPolicyNever)
	kept := exited(0)
	kept.Name = keptInitName
	pod.Status.InitContainerStatuses = []v1.ContainerStatus{kept}

	remote := types.PodStatus{PodName: pod.Name, InitContainers: []v1.ContainerStatus{{
		Name: "warmup", State: v1.ContainerState{Running: &v1.ContainerStateRunning{}},
	}}}
	handleInitContainersUpdate(t.Context(), remote, pod, 1)

	require.Len(t, pod.Status.InitContainerStatuses, 2)
	assert.Equal(t, kept, pod.Status.InitContainerStatuses[0])
	assert.Equal(t, "warmup", pod.Status.InitContainerStatuses[1].Name)
	assert.NotNil(t, pod.Status.InitContainerStatuses[1].State.Running)
}

func TestKeptContainerLogs(t *testing.T) {
	keptInitPollInterval = 10 * time.Millisecond
	t.Cleanup(func() { keptInitPollInterval = 2 * time.Second })

	read := func(t *testing.T, p *Provider, pod *v1.Pod, container string) string {
		t.Helper()
		rc, err := p.GetLogs(t.Context(), pod.Namespace, pod.Name, container, api.ContainerLogOpts{})
		require.NoError(t, err)
		defer rc.Close()
		out, err := io.ReadAll(rc)
		require.NoError(t, err)
		return string(out)
	}

	t.Run("read from the shadow while it runs, kept once it ended", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		shadow := shadowOf(t, pod, exited(0))
		client := fake.NewSimpleClientset(pod, shadow)
		p := keptProvider(client, pod)

		assert.Equal(t, "fake logs", read(t, p, pod, keptInitName), "the fake clientset answers every log request so")

		require.NoError(t, p.waitForKeptInitContainers(p.trackKeptInitWait(t.Context(), pod), pod))
		require.NoError(t, client.CoreV1().Pods(shadow.Namespace).Delete(t.Context(), shadow.Name, metav1.DeleteOptions{}))
		assert.Equal(t, "fake logs", read(t, p, pod, keptInitName), "the shadow is gone, the saved log remains")
	})

	// A kept regular container, or a sidecar, is still running when the init containers'
	// logs are saved: its log is saved again when the shadow of the ended pod goes.
	t.Run("a kept container's log is kept when the shadow of the ended pod goes", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		pod.Annotations[annDisableOffloadContainers] = testAppName
		pod.Status.Phase = v1.PodSucceeded
		shadow := shadowOf(t, pod, exited(0))
		client := fake.NewSimpleClientset(pod, shadow)
		p := keptProvider(client, pod)

		p.releaseShadowOfEndedPod(t.Context(), pod)
		require.NoError(t, client.CoreV1().Pods(shadow.Namespace).Delete(t.Context(), shadow.Name, metav1.DeleteOptions{}))

		assert.Equal(t, "fake logs", read(t, p, pod, testAppName), "the log of the kept container must outlive the shadow")
	})

	t.Run("no shadow and nothing saved", func(t *testing.T) {
		pod := podKeepingInit(v1.RestartPolicyNever)
		p := keptProvider(fake.NewSimpleClientset(pod), pod)
		_, err := p.GetLogs(t.Context(), pod.Namespace, pod.Name, keptInitName, api.ContainerLogOpts{})
		require.ErrorContains(t, err, "no longer exists")
	})

	t.Run("options reach the shadow's log request", func(t *testing.T) {
		since := time.Date(2026, 10, 23, 9, 0, 0, 0, time.UTC)
		o := shadowLogOptions(keptInitName, api.ContainerLogOpts{Tail: 5, LimitBytes: 100, SinceSeconds: 60, SinceTime: since, Follow: true})
		assert.Equal(t, keptInitName, o.Container)
		assert.Equal(t, int64(5), *o.TailLines)
		assert.Equal(t, int64(100), *o.LimitBytes)
		assert.Equal(t, int64(60), *o.SinceSeconds)
		assert.True(t, o.SinceTime.Time.Equal(since))
		assert.True(t, o.Follow)
		assert.Nil(t, shadowLogOptions(keptInitName, api.ContainerLogOpts{}).TailLines)
	})
}

// stubShadowLog replaces readShadowLog for one test.
func stubShadowLog(t *testing.T, read func(ctx context.Context, container string) ([]byte, error)) {
	t.Helper()
	saved := readShadowLog
	readShadowLog = func(ctx context.Context, _ kubernetes.Interface, _, _ string, opts *v1.PodLogOptions) ([]byte, error) {
		return read(ctx, opts.Container)
	}
	t.Cleanup(func() { readShadowLog = saved })
}

// A log request the kubelet never answers must not hold up the status loop or the
// submission: the save gives up after keptLogSaveTimeout and the earlier log stays.
func TestSaveKeptLogsReadTimeout(t *testing.T) {
	defaultTimeout := keptLogSaveTimeout
	keptLogSaveTimeout = 50 * time.Millisecond
	t.Cleanup(func() { keptLogSaveTimeout = defaultTimeout })
	stubShadowLog(t, func(ctx context.Context, _ string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	pod := podKeepingInit(v1.RestartPolicyNever)
	p := keptProvider(fake.NewSimpleClientset(), pod)
	p.keptLogs.Store(string(pod.UID), map[string][]byte{keptInitName: []byte("earlier")})

	start := time.Now()
	failed, stalled := p.saveKeptLogs(t.Context(), string(pod.UID), shadowOf(t, pod, exited(0)), getLocalInitContainers(pod))
	assert.Less(t, time.Since(start), 5*time.Second, "a stalled read must time out")
	assert.Equal(t, 1, failed)
	assert.True(t, stalled)
	saved, ok := p.keptLogs.Load(string(pod.UID))
	require.True(t, ok)
	assert.Equal(t, "earlier", string(saved.(map[string][]byte)[keptInitName]), "a read that times out keeps what was saved before")
}

// A container that never started has no log: it is not read and not counted as failed.
func TestSaveKeptLogsSkipsContainerThatNeverStarted(t *testing.T) {
	var reads atomic.Int32
	stubShadowLog(t, func(context.Context, string) ([]byte, error) {
		reads.Add(1)
		return []byte("log"), nil
	})
	pod := podKeepingInit(v1.RestartPolicyNever)
	p := keptProvider(fake.NewSimpleClientset(), pod)
	waiting := v1.ContainerStatus{State: v1.ContainerState{Waiting: &v1.ContainerStateWaiting{Reason: "PodInitializing"}}}

	failed, _ := p.saveKeptLogs(t.Context(), string(pod.UID), shadowOf(t, pod, waiting), getLocalInitContainers(pod))
	assert.Equal(t, 0, failed)
	assert.Zero(t, reads.Load())
}

// When the logs of an ended pod's kept containers cannot be saved, its shadow stays for
// the next status passes; once keptLogRetryWindow has passed it goes without them.
func TestReleaseShadowRetriesLogCapture(t *testing.T) {
	ended := func() *v1.Pod {
		pod := podKeepingInit(v1.RestartPolicyNever)
		pod.Status.Phase = v1.PodSucceeded
		return pod
	}
	released := func(p *Provider, pod *v1.Pod) bool {
		_, ok := p.shadowsReleased.Load(string(pod.UID))
		return ok
	}

	t.Run("the shadow goes once the retry window has passed", func(t *testing.T) {
		defaultWindow := keptLogRetryWindow
		keptLogRetryWindow = time.Hour
		t.Cleanup(func() { keptLogRetryWindow = defaultWindow })
		stubShadowLog(t, func(context.Context, string) ([]byte, error) { return nil, errors.New("kubelet unreachable") })
		pod := ended()
		p := keptProvider(fake.NewSimpleClientset(pod, shadowOf(t, pod, exited(0))), pod)
		for i := 1; i <= 3; i++ {
			p.releaseShadowOfEndedPod(t.Context(), pod)
			assert.False(t, released(p, pod), "attempt %d failed within the window: the shadow must stay", i)
		}
		keptLogRetryWindow = 0
		p.releaseShadowOfEndedPod(t.Context(), pod)
		assert.True(t, released(p, pod), "after the window the shadow goes")
		_, kept := p.keptLogRetrySince.Load(string(pod.UID))
		assert.False(t, kept)
	})

	t.Run("a failed listing of the shadow keeps it for another attempt", func(t *testing.T) {
		var reads atomic.Int32
		stubShadowLog(t, func(context.Context, string) ([]byte, error) {
			reads.Add(1)
			return []byte("log"), nil
		})
		pod := ended()
		client := fake.NewSimpleClientset(pod, shadowOf(t, pod, exited(0)))
		client.PrependReactor("list", "pods", func(k8stesting.Action) (bool, runtime.Object, error) {
			return true, nil, errors.New("API server unavailable")
		})
		p := keptProvider(client, pod)
		p.releaseShadowOfEndedPod(t.Context(), pod)
		assert.False(t, released(p, pod), "the shadow could not be read: it must stay")
		assert.Zero(t, reads.Load())
	})

	t.Run("a later attempt saves the log", func(t *testing.T) {
		var calls atomic.Int32
		stubShadowLog(t, func(context.Context, string) ([]byte, error) {
			if calls.Add(1) == 1 {
				return nil, errors.New("kubelet unreachable")
			}
			return []byte("the end"), nil
		})
		pod := ended()
		p := keptProvider(fake.NewSimpleClientset(pod, shadowOf(t, pod, exited(0))), pod)
		p.releaseShadowOfEndedPod(t.Context(), pod)
		assert.False(t, released(p, pod))
		p.releaseShadowOfEndedPod(t.Context(), pod)
		assert.True(t, released(p, pod))
		saved, ok := p.keptLogs.Load(string(pod.UID))
		require.True(t, ok)
		assert.Equal(t, "the end", string(saved.(map[string][]byte)[keptInitName]))
	})
}

// DeletePod arrives while the status loop holds the release claim and a log read that
// then fails is in flight. DeletePod leaves the cleanup to the claim holder, so the
// failed capture must remove the shadow instead of retrying.
func TestReleaseShadowDeletePodDuringFailedCapture(t *testing.T) {
	var n atomic.Int32
	var method, path atomic.Value
	p, _ := newDeleteTestProvider(t, deleteHandler(&n, &method, &path, http.StatusOK))
	pod := podKeepingInit(v1.RestartPolicyNever)
	pod.Status.Phase = v1.PodSucceeded
	identity, err := computeShadowResourceIdentity(pod)
	require.NoError(t, err)
	meta := metav1.ObjectMeta{Name: identity.Name, Namespace: identity.Namespace}
	client := fake.NewSimpleClientset(&appsv1.Deployment{ObjectMeta: meta}, &v1.Service{ObjectMeta: meta}, shadowOf(t, pod, exited(0)))
	p.clientSet = client
	p.pods = map[string]*v1.Pod{string(pod.UID): pod}

	started := make(chan struct{})
	release := make(chan struct{})
	stubShadowLog(t, func(context.Context, string) ([]byte, error) {
		close(started)
		<-release
		return nil, errors.New("kubelet unreachable")
	})
	done := make(chan struct{})
	go func() { p.releaseShadowOfEndedPod(t.Context(), pod); close(done) }()
	<-started
	require.NoError(t, p.DeletePod(t.Context(), pod))
	close(release)
	<-done

	_, err = client.AppsV1().Deployments(identity.Namespace).Get(t.Context(), identity.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "the shadow Deployment must be removed")
}

// The window inside DeletePod: it took the release claim, so it skips the cleanup, but
// has not forgotten the pod yet. The failed capture must not give the claim back for a
// retry; it removes the shadow itself.
func TestReleaseShadowClaimTakenDuringFailedCapture(t *testing.T) {
	pod := podKeepingInit(v1.RestartPolicyNever)
	pod.Status.Phase = v1.PodSucceeded
	identity, err := computeShadowResourceIdentity(pod)
	require.NoError(t, err)
	meta := metav1.ObjectMeta{Name: identity.Name, Namespace: identity.Namespace}
	client := fake.NewSimpleClientset(&appsv1.Deployment{ObjectMeta: meta}, &v1.Service{ObjectMeta: meta}, shadowOf(t, pod, exited(0)))
	p := keptProvider(client, pod)
	stubShadowLog(t, func(context.Context, string) ([]byte, error) {
		_, held := p.shadowsReleased.LoadAndDelete(string(pod.UID)) // what DeletePod does first
		require.True(t, held)
		return nil, errors.New("kubelet unreachable")
	})

	p.releaseShadowOfEndedPod(t.Context(), pod)

	_, err = client.AppsV1().Deployments(identity.Namespace).Get(t.Context(), identity.Name, metav1.GetOptions{})
	assert.True(t, apierrors.IsNotFound(err), "the shadow Deployment must be removed")
}

// A save that ran into keptLogSaveTimeout is not retried: a hung kubelet must cost the
// status loop one timeout per pod, not one per pass.
func TestReleaseShadowDoesNotRetryAStalledSave(t *testing.T) {
	defaultTimeout := keptLogSaveTimeout
	keptLogSaveTimeout = 20 * time.Millisecond
	t.Cleanup(func() { keptLogSaveTimeout = defaultTimeout })
	stubShadowLog(t, func(ctx context.Context, _ string) ([]byte, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	})
	pod := podKeepingInit(v1.RestartPolicyNever)
	pod.Status.Phase = v1.PodSucceeded
	p := keptProvider(fake.NewSimpleClientset(pod, shadowOf(t, pod, exited(0))), pod)

	p.releaseShadowOfEndedPod(t.Context(), pod)
	_, released := p.shadowsReleased.Load(string(pod.UID))
	assert.True(t, released, "after a stalled save the shadow goes at once")
}
