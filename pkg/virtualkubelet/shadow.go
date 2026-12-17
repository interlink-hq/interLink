package virtualkubelet

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"regexp"
	"strings"

	"github.com/containerd/containerd/log"
	v1 "k8s.io/api/core/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	k8stypes "k8s.io/apimachinery/pkg/types"
)

// shadowResourcePrefix is prepended to shadow resource names created in the
// offloaded pod's own namespace, so they cannot collide with the pod itself.
const shadowResourcePrefix = "shadow-"

// shadowNamespaceSuffix is appended to the offloaded pod's namespace to build
// the dedicated namespace shadow resources live in by default.
const shadowNamespaceSuffix = "-shadow"

// shadowNodeConfigMapSuffix names the per-shadow ConfigMap carrying the remote
// compute node the workload was allocated on.
const shadowNodeConfigMapSuffix = "-node"

// shadowNodeNameKey is the key inside that ConfigMap holding the node name.
const shadowNodeNameKey = "compute-node"

// shadowSocketDirKey is the key inside that ConfigMap holding the directory on the
// compute node where the pod's unix sockets live.
const shadowSocketDirKey = "socket-dir"

// shadowOfLabel carries, on the pods of a shadow, the UID of the pod the shadow
// stands for. The shadow's name cannot tell the generations apart: a pod recreated
// under its name, such as a StatefulSet replica, gets a shadow with the same name as
// the previous one, whose pods may still be around.
const shadowOfLabel = "interlink.eu/shadow-of"

// maxComputeNodeNameLen is the longest DNS name, and so the longest thing a plugin
// can legitimately report as a compute node.
const maxComputeNodeNameLen = 253

// computeNodeNamePattern matches a hostname or an IP literal and nothing else. The
// shadow interpolates the reported node into a shell command, both locally and on
// the login node, so anything outside this set has to be refused rather than
// escaped: a name containing a space injects an extra ssh argument
// (`-oProxyCommand=...` runs a command in the shadow), and one containing a quote
// or `$(` breaks out of the relay command in exec mode.
var computeNodeNamePattern = regexp.MustCompile(`^[A-Za-z0-9]([A-Za-z0-9._:-]*[A-Za-z0-9])?$`)

// isValidComputeNodeName reports whether a plugin-supplied node name is safe to put
// in front of ssh.
func isValidComputeNodeName(nodeName string) bool {
	return len(nodeName) <= maxComputeNodeNameLen && computeNodeNamePattern.MatchString(nodeName)
}

// maxSocketDirLen keeps the longest socket path the shadow builds,
// <dir>/fwd-65535.sock, within the 107 bytes a unix socket path can hold.
const maxSocketDirLen = 92

// socketDirPattern matches an absolute path made of plain segments. The shadow
// puts the directory in ssh arguments and in commands run on the node, so it is
// held to the same rule as the node name: refused, never escaped. A segment
// cannot start with a dot, which also keeps out "." and "..".
var socketDirPattern = regexp.MustCompile(`^(/[A-Za-z0-9_][A-Za-z0-9._-]*)+$`)

// isValidSocketDir reports whether a plugin-supplied socket directory is safe to
// hand to the shadow.
func isValidSocketDir(dir string) bool {
	return len(dir) <= maxSocketDirLen && socketDirPattern.MatchString(dir)
}

func sanitizeDNSName(name string) string {
	// Convert to lowercase
	name = strings.ToLower(name)

	// Replace any invalid characters with hyphens
	var builder strings.Builder
	for _, r := range name {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			builder.WriteRune(r)
		} else {
			builder.WriteRune('-')
		}
	}
	name = builder.String()

	// Remove leading and trailing hyphens
	name = strings.Trim(name, "-")

	// Collapse consecutive hyphens into a single hyphen
	for strings.Contains(name, "--") {
		name = strings.ReplaceAll(name, "--", "-")
	}

	// Truncate to 63 characters (max label length)
	if len(name) > 63 {
		name = name[:63]
		// Ensure we don't end with a hyphen after truncation
		name = strings.TrimRight(name, "-")
	}

	// If the result is empty, provide a default
	if name == "" {
		name = "default"
	}

	return name
}

// sanitizeFullDNSName sanitizes a full DNS name (with dots) to ensure it meets RFC 1123 requirements
func sanitizeFullDNSName(fullName string) string {
	// Split by dots to handle each label separately
	labels := strings.Split(fullName, ".")

	// Sanitize each label
	sanitizedLabels := make([]string, 0, len(labels))
	for _, label := range labels {
		if label == "" {
			continue
		}
		sanitized := sanitizeDNSName(label)
		if sanitized != "" {
			sanitizedLabels = append(sanitizedLabels, sanitized)
		}
	}

	// Rejoin with dots
	result := strings.Join(sanitizedLabels, ".")

	// Ensure total length doesn't exceed 253 characters
	if len(result) > 253 {
		// Truncate from the beginning (keeping the domain suffix)
		excess := len(result) - 253
		result = result[excess:]
		// Make sure we don't start with a dot after truncation
		result = strings.TrimLeft(result, ".")
	}

	return result
}

// uniqueTruncate shortens a name and adds an 8-character hash to prevent naming collisions.
func uniqueTruncate(s string, maxLen int, full string) string {
	if len(s) <= maxLen {
		return s
	}
	h := sha256.Sum256([]byte(full))
	suffix := hex.EncodeToString(h[:4])
	keep := maxLen - len(suffix) - 1
	return strings.TrimRight(s[:keep], "-") + "-" + suffix
}

type shadowResourceIdentity struct {
	Name      string
	Namespace string
	// OwnerUID is the UID of the pod the shadow serves. Shadow resources are named
	// after the pod, so a pod recreated under the same name reuses those names; the
	// UID, stamped as a label, tells which pod a resource belongs to.
	OwnerUID string
	// PodName and PodNamespace name that pod.
	PodName      string
	PodNamespace string
}

// ownerPod is the namespace/name stamped as shadowOwnerPodAnnotation.
func (identity shadowResourceIdentity) ownerPod() string {
	if identity.PodName == "" {
		return ""
	}
	return identity.PodNamespace + "/" + identity.PodName
}

func isShadowSameNamespace(pod *v1.Pod) bool {
	if pod == nil || pod.Annotations == nil {
		return false
	}
	return pod.Annotations["interlink.eu/shadow-same-ns"] == valueTrue
}

func computeShadowResourceIdentity(pod *v1.Pod) (shadowResourceIdentity, error) {
	if pod == nil {
		return shadowResourceIdentity{}, fmt.Errorf("pod is nil")
	}
	if pod.Namespace == "" {
		return shadowResourceIdentity{}, fmt.Errorf("pod namespace is empty")
	}

	var name, namespace string
	if isShadowSameNamespace(pod) {
		name, namespace = computeShadowResourceNamesForSameNamespace(pod.Name, pod.Namespace)
	} else {
		name, namespace = computeShadowResourceNames(pod.Name, pod.Namespace)
	}

	identity := shadowResourceIdentity{
		Name: name, Namespace: namespace,
		OwnerUID: string(pod.UID), PodName: pod.Name, PodNamespace: pod.Namespace,
	}
	if len(fmt.Sprintf("%s-%s", identity.Name, identity.Namespace)) > 63 {
		return shadowResourceIdentity{}, fmt.Errorf("shadow ingress hostname label %q exceeds 63 characters; shorten pod/namespace or disable interlink.eu/shadow-same-ns", fmt.Sprintf("%s-%s", identity.Name, identity.Namespace))
	}

	return identity, nil
}

func computeShadowResourceNamesForSameNamespace(podName, podNamespace string) (resourceBaseName, namespace string) {
	// Sanitize namespace and pod name for DNS compliance
	sanitizedNamespace := sanitizeDNSName(podNamespace)
	sanitizedPodName := sanitizeDNSName(podName)

	// Use the original namespace. Do not truncate it: in same-namespace mode
	// resources must be created in the pod's real namespace.
	namespace = podNamespace

	// Create a unique resource name to avoid conflicts in the same namespace
	resourceBaseName = shadowResourcePrefix + sanitizedPodName + "-" + sanitizedNamespace
	// Hash on the unsanitized names: sanitizeDNSName truncates to 63 chars, long pods could still collide
	fullBaseName := shadowResourcePrefix + podName + "-" + podNamespace

	// Ensure resourceBaseName doesn't exceed 63 characters
	if len(resourceBaseName) > 63 {
		// Truncate while keeping some of both names
		maxPodNameLen := 28
		maxNsLen := 28
		if len(sanitizedPodName) > maxPodNameLen {
			sanitizedPodName = uniqueTruncate(sanitizedPodName, maxPodNameLen, fullBaseName)
		}
		if len(sanitizedNamespace) > maxNsLen {
			sanitizedNamespace = sanitizedNamespace[:maxNsLen]
		}
		resourceBaseName = shadowResourcePrefix + sanitizedPodName + "-" + sanitizedNamespace
		resourceBaseName = strings.TrimRight(resourceBaseName, "-")
	}

	// Additional check for total length after combining with namespace
	ingressFirstLabel := fmt.Sprintf("%s-%s", resourceBaseName, namespace)
	if len(ingressFirstLabel) > 63 {
		maxNameLen := 63 - len(namespace) - 1
		if maxNameLen > 9 && len(resourceBaseName) > maxNameLen { // >9: room for the 8-char hash suffix
			resourceBaseName = uniqueTruncate(resourceBaseName, maxNameLen, fullBaseName)
		}
	}

	return resourceBaseName, namespace
}

func computeShadowResourceNames(podName, podNamespace string) (resourceBaseName, shadowNamespace string) {
	// Sanitize namespace and pod name for DNS compliance
	sanitizedNamespace := sanitizeDNSName(podNamespace)
	sanitizedPodName := sanitizeDNSName(podName)

	shadowNamespace = sanitizedNamespace + shadowNamespaceSuffix
	// Ensure shadowNamespace is valid (max 63 chars for namespace)
	if len(shadowNamespace) > 63 {
		shadowNamespace = sanitizedNamespace[:min(63-len(shadowNamespaceSuffix), len(sanitizedNamespace))] + shadowNamespaceSuffix
	}

	resourceBaseName = sanitizedPodName + "-" + sanitizedNamespace
	fullBaseName := podName + "-" + podNamespace
	// Ensure resourceBaseName doesn't exceed 63 characters
	if len(resourceBaseName) > 63 {
		// Truncate while keeping some of both names
		maxPodNameLen := 31
		maxNsLen := 31
		if len(sanitizedPodName) > maxPodNameLen {
			sanitizedPodName = uniqueTruncate(sanitizedPodName, maxPodNameLen, fullBaseName)
		}
		if len(sanitizedNamespace) > maxNsLen {
			sanitizedNamespace = sanitizedNamespace[:maxNsLen]
		}
		resourceBaseName = sanitizedPodName + "-" + sanitizedNamespace
		resourceBaseName = strings.TrimRight(resourceBaseName, "-")
	}

	ingressFirstLabel := fmt.Sprintf("%s-%s", resourceBaseName, shadowNamespace)
	if len(ingressFirstLabel) > 63 {
		// If combined length exceeds 63, we need to truncate
		// Strategy: keep both parts but truncate proportionally
		maxNameLen := 31
		maxNsLen := 31

		truncatedName := resourceBaseName
		if len(truncatedName) > maxNameLen {
			truncatedName = uniqueTruncate(truncatedName, maxNameLen, fullBaseName)
		}

		truncatedNs := shadowNamespace
		if len(truncatedNs) > maxNsLen {
			// Shorten the namespace part and keep the suffix. Cutting the suffix off
			// would put the shadow, and the credentials it gets, in whatever namespace
			// has that prefix as its name, such as the pod's own. The hash keeps long
			// namespaces that share a prefix apart.
			nsPart := uniqueTruncate(sanitizeDNSName(podNamespace), maxNsLen-len(shadowNamespaceSuffix), podNamespace)
			truncatedNs = nsPart + shadowNamespaceSuffix
		}

		resourceBaseName = truncatedName
		shadowNamespace = truncatedNs
	}

	return resourceBaseName, shadowNamespace
}

// hasShadow reports whether a shadow Deployment is rendered for this pod, either
// because the pod exposes ports over a tunnel or because mesh networking wraps
// every offloaded pod.
func (p *Provider) hasShadow(pod *v1.Pod) bool {
	return p.hasTunnelShadow(pod) || hasKeptContainers(pod)
}

// shadowNodeConfigMapName returns the ConfigMap carrying the compute node name
// for the given shadow.
func shadowNodeConfigMapName(shadowName string) string {
	return shadowName + shadowNodeConfigMapSuffix
}

// resetShadowNodeConfigMap creates, or blanks, the per-shadow node ConfigMap.
// The shadow is rendered before the remote batch system has allocated anything,
// so the ConfigMap has to exist - and be mountable - while still empty. Blanking
// an existing one stops a previous run's node from being tunnelled to. The cleanup
// of a deleted pod with the same name can remove an existing one in between, in
// which case it is created again.
func (p *Provider) resetShadowNodeConfigMap(ctx context.Context, identity shadowResourceIdentity) error {
	cm := &v1.ConfigMap{
		ObjectMeta: metav1.ObjectMeta{
			Name:      shadowNodeConfigMapName(identity.Name),
			Namespace: identity.Namespace,
		},
		Data: map[string]string{shadowNodeNameKey: "", shadowSocketDirKey: ""},
	}
	stampShadowOwner(cm, identity.OwnerUID, identity.ownerPod())

	configMaps := p.clientSet.CoreV1().ConfigMaps(identity.Namespace)
	for attempt := 0; ; attempt++ {
		_, err := configMaps.Create(ctx, cm, metav1.CreateOptions{})
		if err == nil {
			return nil
		}
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create shadow node configmap %s/%s: %w", identity.Namespace, cm.Name, err)
		}
		_, err = configMaps.Update(ctx, cm, metav1.UpdateOptions{})
		if err == nil {
			return nil
		}
		if !apierrors.IsNotFound(err) || attempt == 2 {
			return fmt.Errorf("failed to reset shadow node configmap %s/%s: %w", identity.Namespace, cm.Name, err)
		}
	}
}

// publishShadowNode records the remote compute node a pod was allocated on, and
// the socket directory its job created there, into its shadow's node ConfigMap,
// so the shadow can direct its tunnel at the right host. The ConfigMap is mounted
// rather than passed as an env var on purpose: kubelet refreshes it in place,
// whereas changing the pod spec would restart the shadow and change the pod IP
// already reported to Kubernetes as the offloaded pod's IP. Both keys go in one
// patch, so the shadow never sees a new node with the previous job's directory.
//
// Repeated calls with unchanged values are dropped, so the status loop does not
// write on every poll. A ConfigMap stamped with another pod's UID belongs to a pod
// recreated under the same name and is left alone; the patch carries the
// resourceVersion read, so it fails rather than overwrite a change made meanwhile.
func (p *Provider) publishShadowNode(ctx context.Context, pod *v1.Pod, nodeName, socketDir string) {
	if nodeName == "" || !p.hasShadow(pod) {
		return
	}
	if !isValidComputeNodeName(nodeName) {
		log.G(ctx).Errorf(
			"Refusing to publish compute node %q for %s/%s: not a hostname or IP address. The shadow passes this to ssh, so it is rejected rather than escaped.",
			nodeName, pod.Namespace, pod.Name)
		return
	}
	if socketDir != "" && !isValidSocketDir(socketDir) {
		log.G(ctx).Errorf(
			"Refusing to publish socket directory %q for %s/%s: not an absolute path of at most %d bytes in [A-Za-z0-9._-]. Publishing the node without it.",
			socketDir, pod.Namespace, pod.Name, maxSocketDirLen)
		socketDir = ""
	}
	published := nodeName + "\x00" + socketDir
	if last, ok := p.shadowNodeNames.Load(string(pod.UID)); ok && last == published {
		return
	}

	identity, err := computeShadowResourceIdentity(pod)
	if err != nil {
		log.G(ctx).Warningf("Failed to compute shadow resource identity for %s/%s: %v", pod.Namespace, pod.Name, err)
		return
	}

	name := shadowNodeConfigMapName(identity.Name)
	configMaps := p.clientSet.CoreV1().ConfigMaps(identity.Namespace)
	current, err := configMaps.Get(ctx, name, metav1.GetOptions{})
	if err != nil {
		log.G(ctx).Warningf("Failed to read shadow configmap %s/%s: %v", identity.Namespace, name, err)
		return
	}
	if owner := current.Labels[shadowOwnerUIDLabel]; owner != "" && identity.OwnerUID != "" && owner != identity.OwnerUID {
		log.G(ctx).Infof("Not publishing compute node %q for %s/%s: shadow configmap %s belongs to pod UID %s",
			nodeName, pod.Namespace, pod.Name, name, owner)
		return
	}

	var nodePatch struct {
		Metadata struct {
			ResourceVersion string `json:"resourceVersion"`
		} `json:"metadata"`
		Data map[string]string `json:"data"`
	}
	nodePatch.Metadata.ResourceVersion = current.ResourceVersion
	nodePatch.Data = map[string]string{shadowNodeNameKey: nodeName, shadowSocketDirKey: socketDir}
	patch, err := json.Marshal(nodePatch)
	if err != nil {
		log.G(ctx).Warningf("Failed to marshal shadow node patch for %s/%s: %v", pod.Namespace, pod.Name, err)
		return
	}

	_, err = configMaps.Patch(ctx, name, k8stypes.StrategicMergePatchType, patch, metav1.PatchOptions{})
	if err != nil {
		log.G(ctx).Warningf("Failed to publish compute node %q to shadow configmap %s/%s: %v", nodeName, identity.Namespace, name, err)
		return
	}

	p.shadowNodeNames.Store(string(pod.UID), published)
	log.G(ctx).Infof("Published compute node %q, socket directory %q for shadow %s/%s", nodeName, socketDir, identity.Namespace, identity.Name)
	p.touchShadowPods(ctx, identity, nodeName)
}

// touchShadowPods annotates the shadow's pods with the published node. The kubelet
// refreshes a ConfigMap volume on its next sync of the pod, up to a minute later
// (71 s measured); a change to the pod makes it sync, and the shadow, which waits
// for the node in that volume, sees it within a second.
func (p *Provider) touchShadowPods(ctx context.Context, identity shadowResourceIdentity, nodeName string) {
	pods, err := p.clientSet.CoreV1().Pods(identity.Namespace).List(ctx, metav1.ListOptions{
		LabelSelector: shadowComponentLabel + "=" + identity.Name,
	})
	if err != nil {
		log.G(ctx).Warningf("Failed to list the pods of shadow %s/%s: %v", identity.Namespace, identity.Name, err)
		return
	}
	var annotate struct {
		Metadata struct {
			Annotations map[string]string `json:"annotations"`
		} `json:"metadata"`
	}
	annotate.Metadata.Annotations = map[string]string{shadowNodeAnnotation: nodeName}
	patch, err := json.Marshal(annotate)
	if err != nil {
		return
	}
	for i := range pods.Items {
		shadow := &pods.Items[i]
		if shadow.DeletionTimestamp != nil || !isShadowPodOf(shadow, identity.OwnerUID) {
			continue
		}
		_, err := p.clientSet.CoreV1().Pods(identity.Namespace).Patch(ctx, shadow.Name, k8stypes.MergePatchType, patch, metav1.PatchOptions{})
		if err != nil {
			log.G(ctx).Warningf("Failed to annotate shadow pod %s/%s with its node: %v", identity.Namespace, shadow.Name, err)
		}
	}
}

// servedThroughShadow reports whether the pod's ports are reached through its shadow:
// its Services then send traffic to the shadow, which forwards it to the remote job.
func (p *Provider) servedThroughShadow(pod *v1.Pod) bool {
	return p.shouldCreateShadow(pod) && (hasExposedPorts(pod) || hasExtraPortsAnnotation(pod))
}

// shadowServing reports whether the shadow of a pod served through it can take the
// pod's traffic; true for any other pod.
func (p *Provider) shadowServing(ctx context.Context, pod *v1.Pod) bool {
	if !p.servedThroughShadow(pod) {
		return true
	}
	identity, err := computeShadowResourceIdentity(pod)
	if err != nil {
		return false
	}
	shadow, err := p.currentShadowPod(ctx, identity)
	if err != nil {
		log.G(ctx).Warningf("Failed to read the shadow of %s/%s: %v", pod.Namespace, pod.Name, err)
		return false
	}
	return shadow != nil && isServingShadowPod(shadow)
}

// setReadyFromShadow makes a running pod ready only while its shadow serves: the
// tunnel comes up after the remote containers run, and until then a client of the
// pod's Services finds nothing behind them.
func setReadyFromShadow(pod *v1.Pod, serving bool) {
	condition := v1.PodCondition{Type: v1.PodReady, Status: v1.ConditionTrue}
	if !serving {
		condition.Status = v1.ConditionFalse
		condition.Reason = "ShadowNotReady"
		condition.Message = "waiting for the shadow's tunnel to the remote job"
		for i := range pod.Status.ContainerStatuses {
			pod.Status.ContainerStatuses[i].Ready = false
		}
	}
	for i := range pod.Status.Conditions {
		if pod.Status.Conditions[i].Type == v1.PodReady {
			if pod.Status.Conditions[i].Status != condition.Status {
				condition.LastTransitionTime = metav1.Now()
			} else {
				condition.LastTransitionTime = pod.Status.Conditions[i].LastTransitionTime
			}
			pod.Status.Conditions[i] = condition
			return
		}
	}
	condition.LastTransitionTime = metav1.Now()
	pod.Status.Conditions = append(pod.Status.Conditions, condition)
}

// releaseShadowOfEndedPod removes the shadow of a pod whose remote job ended.
// Kubernetes keeps a Failed or Succeeded pod until something deletes it, and the
// shadow used to go only in DeletePod. Until then it stayed Ready, matched the
// pod's Services and tunnelled to a compute node where nothing listens any more,
// so requests balanced onto it were reset.
func (p *Provider) releaseShadowOfEndedPod(ctx context.Context, pod *v1.Pod) {
	if pod.Status.Phase != v1.PodFailed && pod.Status.Phase != v1.PodSucceeded {
		return
	}
	if !p.hasShadow(pod) {
		return
	}
	if _, done := p.shadowsReleased.LoadOrStore(string(pod.UID), true); done {
		return
	}
	identity, err := computeShadowResourceIdentity(pod)
	if err != nil {
		log.G(ctx).Warningf("Failed to compute shadow resource identity for %s/%s: %v", pod.Namespace, pod.Name, err)
		return
	}
	// Their logs go with the shadow: keep the last ones, sidecars and kept containers
	// included, which were still running when the init containers' logs were saved. When
	// reading the shadow or a log fails before keptLogSaveTimeout, the shadow stays for
	// the next status passes, within keptLogRetryWindow; after a timeout it goes at once.
	if kept := append(getLocalInitContainers(pod), getLocalContainers(pod)...); len(kept) > 0 {
		failed, stalled := 0, false
		shadow, err := p.currentShadowPod(ctx, identity)
		switch {
		case err != nil:
			log.G(ctx).Warningf("Failed to read the shadow of %s/%s: %v", pod.Namespace, pod.Name, err)
			failed = 1
		case shadow != nil:
			failed, stalled = p.saveKeptLogs(ctx, string(pod.UID), shadow, kept)
		}
		// The claim goes back for the next pass. DeletePod skips the cleanup while the
		// claim is held and takes it: if it did meanwhile, the cleanup is left to here.
		if failed > 0 && !stalled && p.retryKeptLogCapture(string(pod.UID)) && p.shadowsReleased.CompareAndDelete(string(pod.UID), true) {
			log.G(ctx).Warningf("Pod %s/%s is %s: the logs of its kept containers were not all saved; its shadow stays for another attempt", pod.Namespace, pod.Name, pod.Status.Phase)
			return
		}
		p.keptLogRetrySince.Delete(string(pod.UID))
	}
	log.G(ctx).Infof("Pod %s/%s is %s: removing its shadow", pod.Namespace, pod.Name, pod.Status.Phase)
	p.cleanupShadowResources(ctx, identity)
	p.forgetShadowNodeName(pod)
}

// isShadowPodOf reports whether a shadow pod may serve the pod with UID podUID: it is
// labelled for that pod, or it predates shadowOfLabel, or the UID is unknown.
func isShadowPodOf(shadowPod *v1.Pod, podUID string) bool {
	of := shadowPod.Labels[shadowOfLabel]
	return of == "" || podUID == "" || of == podUID
}

// ownerIsCurrentPod reports whether the pod a shadow resource is stamped for still
// exists: the pod named by its shadowOwnerPodAnnotation (the pod of identity when it
// has none) has the UID of its shadowOwnerUIDLabel. The name comes from the resource
// because two pods can share a shadow name: sanitising maps web.0 and web-0 to one.
// Otherwise the owner is gone and its cleanup never ran (it was deleted while the
// virtual kubelet was down, say), so its leftovers are deleted. When the pod cannot
// be read, the resource is kept.
func (p *Provider) ownerIsCurrentPod(ctx context.Context, identity shadowResourceIdentity, obj metav1.Object) bool {
	namespace, name, found := strings.Cut(obj.GetAnnotations()[shadowOwnerPodAnnotation], "/")
	if !found {
		namespace, name = identity.PodNamespace, identity.PodName
	}
	if name == "" {
		return true
	}
	pod, err := p.clientSet.CoreV1().Pods(namespace).Get(ctx, name, metav1.GetOptions{})
	if apierrors.IsNotFound(err) {
		return false
	}
	if err != nil {
		log.G(ctx).Warningf("Failed to read pod %s/%s: %v", namespace, name, err)
		return true
	}
	return string(pod.UID) == obj.GetLabels()[shadowOwnerUIDLabel]
}

// indexShadowPods groups the shadow pods by the UID of the pod they stand for, read
// from shadowOfLabel. The pods of a shadow rendered before that label existed are
// left out, so their virtual pod keeps the IP it was created with.
func indexShadowPods(pods []v1.Pod) map[string][]*v1.Pod {
	index := make(map[string][]*v1.Pod)
	for i := range pods {
		uid := pods[i].Labels[shadowOfLabel]
		if uid == "" {
			continue
		}
		index[uid] = append(index[uid], &pods[i])
	}
	return index
}

// refreshShadowPodIP moves the virtual pod's IP to the pod that now runs its shadow.
// The IP is taken from the shadow pod at creation, and that pod can be replaced at
// any time afterwards (an eviction, a node drain, a rescheduling): the virtual pod
// would keep reporting an address nothing answers on, and every Service selecting it
// would keep sending traffic there. Reporting the shadow Service's ClusterIP instead
// would break those Services: their endpoint would be a Service IP, which kube-proxy
// does not route.
//
// shadowPods is the index built by indexShadowPods from the pods of the cluster.
func (p *Provider) refreshShadowPodIP(ctx context.Context, pod *v1.Pod, shadowPods map[string][]*v1.Pod) {
	if !p.hasTunnelShadow(pod) {
		return
	}
	// These pods get their address from the VPN or from the annotation, not from the
	// shadow (see CreatePod).
	if _, ok := pod.Annotations["interlink.eu/pod-vpn"]; ok {
		return
	}
	if _, ok := pod.Annotations["interlink.eu/pod-ip"]; ok {
		return
	}

	p.podsMu.Lock()
	defer p.podsMu.Unlock()

	canonical, ok := p.pods[string(pod.UID)]
	if !ok {
		return
	}
	identity, err := computeShadowResourceIdentity(canonical)
	if err != nil {
		return
	}
	var candidates []*v1.Pod
	for _, candidate := range shadowPods[string(pod.UID)] {
		if candidate.Namespace != identity.Namespace || candidate.Labels[shadowComponentLabel] != identity.Name {
			continue
		}
		candidates = append(candidates, candidate)
	}
	ip := currentShadowPodIP(canonical.Status.PodIP, candidates)
	if ip == "" || ip == canonical.Status.PodIP {
		return
	}

	log.G(ctx).Infof("Shadow pod of %s/%s replaced: moving the pod IP from %s to %s",
		pod.Namespace, pod.Name, canonical.Status.PodIP, ip)
	// PodPhase puts the shadow pod IP in both fields at creation. The lists follow
	// them: the API server rejects a status whose hostIPs[0] differs from hostIP.
	canonical.Status.PodIP = ip
	canonical.Status.PodIPs = []v1.PodIP{{IP: ip}}
	canonical.Status.HostIP = ip
	canonical.Status.HostIPs = []v1.HostIP{{IP: ip}}
}

// currentShadowPodIP returns the IP a virtual pod should report among the pods of its
// shadow, given the one it reports: that one while its pod still serves, otherwise
// the newest serving pod's. It returns "" when none serves, so the IP only moves once
// the replacement is ready.
func currentShadowPodIP(reportedIP string, shadowPods []*v1.Pod) string {
	var newest *v1.Pod
	for _, shadowPod := range shadowPods {
		if !isServingShadowPod(shadowPod) {
			continue
		}
		if shadowPod.Status.PodIP == reportedIP {
			return reportedIP
		}
		if newest == nil || newest.CreationTimestamp.Before(&shadowPod.CreationTimestamp) {
			newest = shadowPod
		}
	}
	if newest == nil {
		return ""
	}
	return newest.Status.PodIP
}

// isServingShadowPod reports whether a shadow pod can take the virtual pod's traffic.
func isServingShadowPod(pod *v1.Pod) bool {
	if pod.DeletionTimestamp != nil || pod.Status.Phase != v1.PodRunning || pod.Status.PodIP == "" {
		return false
	}
	for _, condition := range pod.Status.Conditions {
		if condition.Type == v1.PodReady {
			return condition.Status == v1.ConditionTrue
		}
	}
	return false
}

// forgetShadowNodeName drops the cached node and socket directory for a pod that is
// going away, so a pod recreated under a new UID starts from a clean slate.
func (p *Provider) forgetShadowNodeName(pod *v1.Pod) {
	p.shadowNodeNames.Delete(string(pod.UID))
}
