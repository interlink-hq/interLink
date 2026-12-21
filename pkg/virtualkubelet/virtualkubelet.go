package virtualkubelet

import (
	"bytes"
	"context"
	"crypto/rand"
	"embed"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"io"
	mathrand "math/rand"
	"net"
	"net/http"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"text/template"
	"time"

	"gopkg.in/yaml.v2"

	"github.com/containerd/containerd/log"
	"github.com/virtual-kubelet/virtual-kubelet/errdefs"
	"github.com/virtual-kubelet/virtual-kubelet/node/api"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	trace "go.opentelemetry.io/otel/trace"
	appsv1 "k8s.io/api/apps/v1"
	v1 "k8s.io/api/core/v1"
	networkingv1 "k8s.io/api/networking/v1"
	apierrors "k8s.io/apimachinery/pkg/api/errors"
	"k8s.io/apimachinery/pkg/api/resource"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/fields"
	"k8s.io/apimachinery/pkg/runtime/serializer"
	utilruntime "k8s.io/apimachinery/pkg/util/runtime"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/kubernetes/scheme"
	"k8s.io/client-go/tools/clientcmd"
	"k8s.io/client-go/tools/record"
	"k8s.io/client-go/util/retry"
	stats "k8s.io/kubelet/pkg/apis/stats/v1alpha1"

	types "github.com/interlink-hq/interlink/pkg/interlink"
	k8stypes "k8s.io/apimachinery/pkg/types"
	gwv1 "sigs.k8s.io/gateway-api/apis/v1"
	gwclient "sigs.k8s.io/gateway-api/pkg/client/clientset/versioned"
)

//go:embed templates/wstunnel-template.yaml templates/wstunnel-wireguard-template.yaml templates/shadow-ssh-template.yaml templates/shadow-kept-template.yaml
var defaultShadowTemplates embed.FS

//go:embed all:templates/mesh.sh
var meshScriptTemplate embed.FS

// init registers the Gateway API types, so the shadow template decoder can read HTTPRoute objects.
func init() {
	utilruntime.Must(gwv1.Install(scheme.Scheme))
}

const (
	DefaultCPUCapacity         = "100"
	DefaultMemoryCapacity      = "3000G"
	DefaultPodCapacity         = "10000"
	DefaultGPUCapacity         = "0"
	DefaultFPGACapacity        = "0"
	DefaultListenPort          = 10250
	DefaultClusterIssuer       = "lets-issuer"
	NamespaceKey               = "namespace"
	NameKey                    = "name"
	CREATE                     = 0
	DELETE                     = 1
	nvidiaGPU                  = "nvidia.com/gpu"
	amdGPU                     = "amd.com/gpu"
	intelGPU                   = "intel.com/gpu"
	xilinxFPGA                 = "xilinx.com/fpga"
	intelFPGA                  = "intel.com/fpga"
	virtualNodeNoScheduleTaint = "virtual-node.interlink/no-schedule"
	DefaultProtocol            = "TCP"
	DefaultWstunnelCommand     = wstunnelClientSetup + `"$WSTUNNEL_DIR/wstunnel" client --http-upgrade-path-prefix %s %s ws://%s:80 &`
	DefaultWstunnelCommandTLS  = wstunnelClientSetup + `"$WSTUNNEL_DIR/wstunnel" client --http-upgrade-path-prefix %s %s wss://%s:443 &`
)

const (
	// WstunnelVersion is the wstunnel release the default client commands and the full mesh script use.
	WstunnelVersion = "v10.4.4"
	// DefaultWSTunnelExecutableURL is the linux-amd64 wstunnel binary for WstunnelVersion.
	DefaultWSTunnelExecutableURL = "https://github.com/interlink-hq/interlink-artifacts/raw/main/wstunnel/" + WstunnelVersion + "/linux-amd64/wstunnel"

	// wstunnelClientSetup keeps one wstunnel binary per version in the user cache directory, so a node
	// downloads it once instead of for every pod, and pods never unpack it into their working directory.
	// The binary is downloaded to a temporary name and renamed, so pods starting at the same time don't
	// run a half written file.
	wstunnelClientSetup = `WSTUNNEL_DIR="${XDG_CACHE_HOME:-${HOME:-/tmp}/.cache}/interlink/wstunnel-` + WstunnelVersion + `"; ` +
		`if [ ! -x "$WSTUNNEL_DIR/wstunnel" ]; then ` +
		`mkdir -p "$WSTUNNEL_DIR" && ` +
		`curl -L -f -k ` + DefaultWSTunnelExecutableURL + ` -o "$WSTUNNEL_DIR/wstunnel.$$" && ` +
		`chmod +x "$WSTUNNEL_DIR/wstunnel.$$" && ` +
		`mv -f "$WSTUNNEL_DIR/wstunnel.$$" "$WSTUNNEL_DIR/wstunnel"; ` +
		`fi; `
)

// Pacing of the pending-deletion reconciliation sweep.
const (
	// valueTrue is the string the boolean node labels and the interlink.eu/*
	// annotations are compared against.
	valueTrue = "true"
	// osVirtualKubelet is the kubernetes.io/os value of a virtual node, and the
	// type it reports in its own labels.
	osVirtualKubelet = "virtual-kubelet"
)

const (
	deleteSweepInterval    = 10 * time.Second
	deleteRetryBaseBackoff = 5 * time.Second
	deleteRetryMaxBackoff  = 5 * time.Minute
)

// Annotations for WireGuard and WStunnel configuration
const (
	annWGPrivateKey                 = "interlink.eu/wg-private-key"       // base64 or plain (your choice)
	annWGPeerPublicKey              = "interlink.eu/wg-peer-public-key"   // client's public key (server peer)
	annWGMTU                        = "interlink.eu/wg-mtu"               // optional, default 1280
	annWgKeepaliveSeconds           = "interlink.eu/wg-keepalive-seconds" // optional, default 25
	annWSTunnelClientCmds           = "interlink.eu/wstunnel-client-commands"
	annWSTunnelExtraPorts           = "interlink.eu/wstunnel-extra-ports" // comma-separated port[:name[:protocol]] entries
	annWGClientSnippet              = "interlink.eu/wireguard-client-snippet"
	annDisableOffloadContainers     = "interlink.eu/disable-offload-containers"      // comma-separated container names
	annDisableOffloadInitContainers = "interlink.eu/disable-offload-init-containers" // comma-separated init container names
	annMeshNetworkDisabled          = "interlink.eu/mesh-network"                    // set to "disabled" to opt out of mesh networking
	annShadowSocketPorts            = "interlink.eu/shadow-socket-ports"             // comma-separated exposed TCP ports served on unix sockets
	shadowOwnerUIDLabel             = "interlink.eu/shadow-owner-uid"
	shadowOwnerPodAnnotation        = "interlink.eu/shadow-owner-pod" // namespace/name of the pod in shadowOwnerUIDLabel
	shadowNodeAnnotation            = "interlink.eu/shadow-node"      // the published compute node, set on the shadow's pods
)

type ShadowTemplateData struct {
	Name                 string
	Namespace            string
	RandomPassword       string
	ExposedPorts         []PortMapping
	ReadinessPort        int32 // first forwarded TCP port, probed for the shadow's readiness
	WildcardDNS          string
	WGPrivateKey         string
	ClientPublicKey      string
	WGMTU                int
	KeepaliveSecs        int
	ClientPrivateKey     string         // only if we generated it
	LocalContainers      []v1.Container // Keep for backward compatibility
	LocalInitContainers  []v1.Container // Keep for backward compatibility
	Volumes              []v1.Volume
	PodLabels            map[string]string // Labels from original pod
	PodAnnotations       map[string]string // Annotations from original pod
	IngressTLS           bool
	IngressClusterIssuer string
	FullMesh             bool
	// KeptOnly marks a shadow that only runs the containers the pod keeps on the
	// cluster: no tunnel, no mesh, no Service.
	KeptOnly bool
	// PauseImage keeps a KeptOnly shadow running once its init containers have ended,
	// in a container named PauseName, a name no kept init container uses.
	PauseImage string
	PauseName  string
	// OwnerUID and OwnerPod are stamped on every shadow resource (see
	// shadowResourceIdentity).
	OwnerUID string
	OwnerPod string
	// NodeConfigMap is the ConfigMap the shadow can mount to learn which remote
	// compute node the workload landed on. It exists from the moment the shadow is
	// created but holds an empty NodeNameKey until the plugin reports the node.
	NodeConfigMap string
	// NodeNameKey is the key inside NodeConfigMap holding the node name.
	NodeNameKey string
	// SocketDirKey is the key inside NodeConfigMap holding the socket directory the
	// job created on the compute node.
	SocketDirKey string
	// NeedsSocketDir is true when the shadow cannot start without a socket
	// directory, because at least one exposed port is a unix socket or the pod
	// has a reverse tunnel.
	NeedsSocketDir bool
	// SSH carries the SSH port-forward settings, used by the ssh shadow template.
	SSH SSHTunnel
	// SSHNodeWaitSeconds is SSH.NodeWaitTimeout in whole seconds, for the shell loop
	// that waits on NodeConfigMap.
	SSHNodeWaitSeconds int
	// PodUID is the UID of the pod the shadow stands for, put on the shadow's pods as
	// shadowOfLabel.
	PodUID string
	// Reverse is the pod's tunnel back into the cluster, nil unless it asked for one.
	Reverse *ReverseTunnel
}

type PortMapping struct {
	Port     int32
	Name     string
	Protocol string
	// Socket marks a port the workload serves on <socket dir>/fwd-<port>.sock
	// instead of 127.0.0.1:<port> (interlink.eu/shadow-socket-ports).
	Socket bool
}

type MeshScriptTemplateData struct {
	WGInterfaceName       string
	WSTunnelExecutableURL string
	WireguardGoURL        string
	WgToolURL             string
	Slirp4netnsURL        string
	WGConfig              string
	DNSServiceIP          string
	RandomPassword        string
	IngressEndpoint       string
	WGMTU                 int
	PodCIDRCluster        string
	ServiceCIDR           string
	UnshareMode           string
	IngressProtocol       string
	IngressPort           int
}

// Provider defines the properties of the virtual kubelet provider
type Provider struct {
	nodeName             string
	node                 *v1.Node
	operatingSystem      string
	internalIP           string
	daemonEndpointPort   int32
	pods                 map[string]*v1.Pod
	podsMu               sync.RWMutex
	config               Config
	startTime            time.Time
	notifier             func(*v1.Pod)
	onNodeChangeCallback func(*v1.Node)
	clientSet            kubernetes.Interface
	gwClientSet          gwclient.Interface
	clientHTTPTransport  *http.Transport
	podIPs               podIPTracker
	// shadowNodeNames caches, per pod UID, the last compute node and socket
	// directory published to that pod's shadow, so the status loop only writes on
	// change.
	shadowNodeNames sync.Map
	// shadowsReleased marks, per pod UID, shadows already removed because their
	// pod ended, so the status loop removes each one once.
	shadowsReleased sync.Map
	// keptInitWaits holds, per pod UID, the cancel function of a pending wait for the
	// pod's kept init containers (see stopKeptInitWait).
	keptInitWaits sync.Map
	// keptLogs holds, per pod UID, the end of the logs of the containers the pod keeps
	// on the cluster (map[string][]byte by container name), saved when its kept init
	// containers ended and again before its shadow is removed.
	keptLogs sync.Map
	// keptLogRetrySince holds, per pod UID, when saving an ended pod's kept logs first
	// failed (see retryKeptLogCapture).
	keptLogRetrySince sync.Map
	// shadowLocks serialise applying a shadow's manifests and cleaning them up, per
	// shadow name (see lockShadow).
	shadowLocks      [64]sync.Mutex
	pendingDeletes   map[string]*pendingDelete
	pendingDeletesMu sync.Mutex
	deleteLoopOnce   sync.Once
	// eventRecorder records Events on the pods this node runs; nil until
	// SetEventRecorder is called.
	eventRecorder record.EventRecorder
}

// pendingDelete tracks a pod whose remote deletion has not been confirmed by the
// plugin yet. Entries live until /delete returns success, so that a pod is never
// dropped from p.pods (leaving its remote job running) because of a transient
// plugin outage.
type pendingDelete struct {
	pod      *v1.Pod
	attempts int
	nextTry  time.Time
	inFlight bool
}

// Increment the given IP address
func incrementIP(ip net.IP) {
	for j := len(ip) - 1; j >= 0; j-- {
		ip[j]++
		if ip[j] > 0 {
			break
		}
	}
}

// podIPsInUse returns the interlink.eu/pod-ip annotation of the given pods.
func podIPsInUse(pods []v1.Pod) []string {
	var ips []string
	for i := range pods {
		if ip, ok := pods[i].Annotations["interlink.eu/pod-ip"]; ok {
			ips = append(ips, ip)
		}
	}
	return ips
}

func findFirstFreeIP(ipList, usedIPs []string, minIP, maxIP int) string {
	usedIPSet := make(map[string]bool)
	for _, ip := range usedIPs {
		usedIPSet[ip] = true
	}

	for _, ip := range ipList {
		if usedIPSet[ip] {
			continue
		}

		var numStr string
		if strings.Contains(ip, ".") {
			parts := strings.Split(ip, ".")
			numStr = parts[len(parts)-1]
		} else {
			numStr = ip
		}

		ipNum, err := strconv.Atoi(numStr)
		if err != nil {
			continue
		}

		if ipNum < minIP || ipNum > maxIP {
			continue
		}

		return ip
	}

	return ""
}

func TracerUpdate(ctx *context.Context, name string, pod *v1.Pod) {
	start := time.Now().Unix()
	tracer := otel.Tracer("interlink-service")

	var span trace.Span
	if pod != nil {
		*ctx, span = tracer.Start(*ctx, name, trace.WithAttributes(
			attribute.String("pod.name", pod.Name),
			attribute.String("pod.namespace", pod.Namespace),
			attribute.Int64("start.timestamp", start),
		))
		log.G(*ctx).Infof("receive %s %q", name, pod.Name)
	} else {
		*ctx, span = tracer.Start(*ctx, name, trace.WithAttributes(
			attribute.Int64("start.timestamp", start),
		))
	}
	defer span.End()
	defer types.SetDurationSpan(start, span)
}

func PodPhase(_ *Provider, phase string, podIP string) (v1.PodStatus, error) {
	now := metav1.NewTime(time.Now())

	var podPhase v1.PodPhase
	var initialized v1.ConditionStatus
	var ready v1.ConditionStatus
	var scheduled v1.ConditionStatus

	switch phase {
	case "Running":
		podPhase = v1.PodRunning
		initialized = v1.ConditionTrue
		ready = v1.ConditionTrue
		scheduled = v1.ConditionTrue
	case "Pending":
		podPhase = v1.PodPending
		initialized = v1.ConditionTrue
		ready = v1.ConditionFalse
		scheduled = v1.ConditionTrue
	case "Failed":
		podPhase = v1.PodFailed
		initialized = v1.ConditionFalse
		ready = v1.ConditionFalse
		scheduled = v1.ConditionFalse
	default:
		return v1.PodStatus{}, fmt.Errorf("invalid pod phase specified: %s", phase)
	}

	return v1.PodStatus{
		Phase:     podPhase,
		HostIP:    podIP,
		PodIP:     podIP,
		StartTime: &now,
		Conditions: []v1.PodCondition{
			{
				Type:   v1.PodInitialized,
				Status: initialized,
			},
			{
				Type:   v1.PodReady,
				Status: ready,
			},
			{
				Type:   v1.PodScheduled,
				Status: scheduled,
			},
		},
	}, nil
}

func NodeCondition(ready bool) []v1.NodeCondition {
	var readyType v1.ConditionStatus
	var netType v1.ConditionStatus
	if ready {
		readyType = v1.ConditionTrue
		netType = v1.ConditionFalse
	} else {
		readyType = v1.ConditionFalse
		netType = v1.ConditionTrue
	}

	return []v1.NodeCondition{
		{
			Type:               "Ready",
			Status:             readyType,
			LastHeartbeatTime:  metav1.Now(),
			LastTransitionTime: metav1.Now(),
			Reason:             "KubeletPending",
			Message:            "kubelet is pending.",
		},
		{
			Type:               "OutOfDisk",
			Status:             v1.ConditionFalse,
			LastHeartbeatTime:  metav1.Now(),
			LastTransitionTime: metav1.Now(),
			Reason:             "KubeletHasSufficientDisk",
			Message:            "kubelet has sufficient disk space available",
		},
		{
			Type:               "MemoryPressure",
			Status:             v1.ConditionFalse,
			LastHeartbeatTime:  metav1.Now(),
			LastTransitionTime: metav1.Now(),
			Reason:             "KubeletHasSufficientMemory",
			Message:            "kubelet has sufficient memory available",
		},
		{
			Type:               "DiskPressure",
			Status:             v1.ConditionFalse,
			LastHeartbeatTime:  metav1.Now(),
			LastTransitionTime: metav1.Now(),
			Reason:             "KubeletHasNoDiskPressure",
			Message:            "kubelet has no disk pressure",
		},
		{
			Type:               "NetworkUnavailable",
			Status:             netType,
			LastHeartbeatTime:  metav1.Now(),
			LastTransitionTime: metav1.Now(),
			Reason:             "RouteCreated",
			Message:            "RouteController created a route",
		},
	}
}

func NodeConditionWithInterlink(ready bool, interlinkStatus v1.ConditionStatus, interlinkReason, interlinkMessage string) []v1.NodeCondition {
	conditions := NodeCondition(ready)

	// Add custom InterLink connectivity condition
	interlinkCondition := v1.NodeCondition{
		Type:               "InterlinkConnectivity",
		Status:             interlinkStatus,
		LastHeartbeatTime:  metav1.Now(),
		LastTransitionTime: metav1.Now(),
		Reason:             interlinkReason,
		Message:            interlinkMessage,
	}

	return append(conditions, interlinkCondition)
}

// defaultEphemeralStorage is advertised when Resources.EphemeralStorage is not set: the
// remote side has its own disks, so the node only must not refuse pods that ask for some.
const defaultEphemeralStorage = "1Ti"

func GetResources(config Config) v1.ResourceList {
	gpuCount := map[string]resource.Quantity{}
	fpgaCount := map[string]resource.Quantity{}

	for _, accelerator := range config.Resources.Accelerators {
		switch accelerator.ResourceType {
		case nvidiaGPU, amdGPU, intelGPU:
			q := resource.MustParse(accelerator.Available)
			existing := gpuCount[accelerator.ResourceType]
			existing.Add(q)
			gpuCount[accelerator.ResourceType] = existing
		case xilinxFPGA, intelFPGA:
			q := resource.MustParse(accelerator.Available)
			existing := fpgaCount[accelerator.ResourceType]
			existing.Add(q)
			fpgaCount[accelerator.ResourceType] = existing
		}
	}

	ephemeralStorage := config.Resources.EphemeralStorage
	if ephemeralStorage == "" {
		ephemeralStorage = defaultEphemeralStorage
	}
	resourceList := v1.ResourceList{
		"cpu":                       resource.MustParse(config.Resources.CPU),
		"memory":                    resource.MustParse(config.Resources.Memory),
		"pods":                      resource.MustParse(config.Resources.Pods),
		v1.ResourceEphemeralStorage: resource.MustParse(ephemeralStorage),
	}

	for resourceType, q := range gpuCount {
		if !q.IsZero() {
			resourceList[v1.ResourceName(resourceType)] = q
		}
	}

	for resourceType, q := range fpgaCount {
		if !q.IsZero() {
			resourceList[v1.ResourceName(resourceType)] = q
		}
	}

	// log the resource list
	for key, value := range resourceList {
		log.G(context.Background()).Infof("Resource %s: %s", key, value.String())
	}

	return resourceList
}

func SetDefaultResource(config *Config) {
	if config.Resources.CPU == "" {
		config.Resources.CPU = DefaultCPUCapacity
	}
	if config.Resources.Memory == "" {
		config.Resources.Memory = DefaultMemoryCapacity
	}
	if config.Resources.Pods == "" {
		config.Resources.Pods = DefaultPodCapacity
	}

	for i, accelerator := range config.Resources.Accelerators {
		if accelerator.Available == "" {
			switch accelerator.ResourceType {
			case nvidiaGPU, amdGPU, intelGPU:
				config.Resources.Accelerators[i].Available = DefaultGPUCapacity
			case xilinxFPGA, intelFPGA:
				config.Resources.Accelerators[i].Available = DefaultFPGACapacity
			}
		}
	}

	if config.Network.IngressTLS && config.Network.IngressClusterIssuer == "" {
		config.Network.IngressClusterIssuer = DefaultClusterIssuer
	}

	// Set default WStunnel command if not provided
	if config.Network.WstunnelCommand == "" {
		config.Network.WstunnelCommand = defaultWstunnelCommand(config.Network.IngressTLS)
	}
}

func defaultWstunnelCommand(ingressTLS bool) string {
	if ingressTLS {
		return DefaultWstunnelCommandTLS
	}
	return DefaultWstunnelCommand
}

// NewProviderConfig takes user-defined configuration and fills the Virtual Kubelet provider struct
func NewProviderConfig(
	config Config,
	nodeName string,
	nodeVersion string,
	operatingSystem string,
	internalIP string,
	daemonEndpointPort int32,
	clientHTTPTransport *http.Transport,
) (*Provider, error) {
	SetDefaultResource(&config)

	lbls := map[string]string{
		"alpha.service-controller.kubernetes.io/exclude-balancer": valueTrue,
		"kubernetes.io/os":       osVirtualKubelet,
		"kubernetes.io/hostname": nodeName,
		"kubernetes.io/role":     "agent",
		"node.kubernetes.io/exclude-from-external-load-balancers": valueTrue,
		"virtual-node.interlink/type":                             osVirtualKubelet,
	}

	taints := []v1.Taint{
		{
			Key:    virtualNodeNoScheduleTaint,
			Value:  strconv.FormatBool(true),
			Effect: v1.TaintEffectNoSchedule,
		},
	}

	// Add custom labels from config
	for _, label := range config.NodeLabels {

		parts := strings.SplitN(label, "=", 2)
		if len(parts) == 2 {
			lbls[parts[0]] = parts[1]
		} else {
			log.G(context.Background()).Warnf("Node label %q is not in the correct format. Should be key=value", label)
		}
	}

	for _, accelerator := range config.Resources.Accelerators {
		switch strings.ToLower(accelerator.ResourceType) {
		case "nvidia.com/gpu":
			lbls["nvidia-gpu-type"] = accelerator.Model
		case "xilinx.com/fpga":
			lbls["xilinx-fpga-type"] = accelerator.Model
		case "intel.com/fpga":
			lbls["intel-fpga-type"] = accelerator.Model
		default:
			log.G(context.Background()).Warnf("Unhandled accelerator resource type: %q", accelerator.ResourceType)
		}
	}

	for _, taint := range config.NodeTaints {
		log.G(context.Background()).Infof("Adding taint key=%q value=%q effect=%q", taint.Key, taint.Value, taint.Effect)

		var effect v1.TaintEffect

		switch taint.Effect {
		case "NoSchedule":
			effect = v1.TaintEffectNoSchedule
		case "PreferNoSchedule":
			effect = v1.TaintEffectPreferNoSchedule
		case "NoExecute":
			effect = v1.TaintEffectNoExecute
		default:
			effect = v1.TaintEffectNoSchedule
			log.G(context.Background()).Warnf("Unknown taint effect %q, defaulting to NoSchedule", taint.Effect)
		}

		taints = append(taints, v1.Taint{
			Key:    taint.Key,
			Value:  taint.Value,
			Effect: effect,
		})
	}

	node := v1.Node{
		ObjectMeta: metav1.ObjectMeta{
			Name:   nodeName,
			Labels: lbls,
		},
		Spec: v1.NodeSpec{
			ProviderID: "external:///" + nodeName,
			Taints:     taints,
			PodCIDR:    config.PodCIDR.Subnet,
		},
		Status: v1.NodeStatus{
			NodeInfo: v1.NodeSystemInfo{
				KubeletVersion:  nodeVersion,
				Architecture:    osVirtualKubelet,
				OperatingSystem: "linux",
			},
			Addresses:       []v1.NodeAddress{{Type: v1.NodeInternalIP, Address: internalIP}},
			DaemonEndpoints: v1.NodeDaemonEndpoints{KubeletEndpoint: v1.DaemonEndpoint{Port: daemonEndpointPort}},
			Capacity:        GetResources(config),
			Allocatable:     GetResources(config),
			Conditions:      NodeCondition(false),
		},
	}

	provider := Provider{
		nodeName:            nodeName,
		node:                &node,
		operatingSystem:     operatingSystem,
		internalIP:          internalIP,
		daemonEndpointPort:  daemonEndpointPort,
		pods:                make(map[string]*v1.Pod),
		pendingDeletes:      make(map[string]*pendingDelete),
		config:              config,
		startTime:           time.Now(),
		clientHTTPTransport: clientHTTPTransport,
	}

	return &provider, nil
}

// NewProvider creates a new Provider, which implements the PodNotifier and other virtual-kubelet interfaces
func NewProvider(
	ctx context.Context,
	providerConfig,
	nodeName,
	nodeVersion,
	operatingSystem string,
	internalIP string,
	daemonEndpointPort int32,
	clientHTTPTransport *http.Transport,
) (*Provider, error) {
	config, err := LoadConfig(ctx, providerConfig)
	if err != nil {
		return nil, err
	}
	log.G(ctx).Info("Init server with config:", config)
	return NewProviderConfig(
		config,
		nodeName,
		nodeVersion,
		operatingSystem,
		internalIP,
		daemonEndpointPort,
		clientHTTPTransport,
	)
}

// LoadConfig loads the given json configuration files and return a VirtualKubeletConfig struct
func LoadConfig(ctx context.Context, providerConfig string) (config Config, err error) {
	log.G(ctx).Info("Loading Virtual Kubelet config from " + providerConfig)
	data, err := os.ReadFile(providerConfig)
	if err != nil {
		return config, err
	}

	config = Config{}
	err = yaml.Unmarshal(data, &config)
	if err != nil {
		log.G(ctx).Fatal(err)
		return config, err
	}

	// config = configMap
	SetDefaultResource(&config)

	if err = NormalizeShadowConfig(&config); err != nil {
		return config, err
	}

	if _, err = resource.ParseQuantity(config.Resources.CPU); err != nil {
		return config, fmt.Errorf("invalid CPU value %v", config.Resources.CPU)
	}
	if _, err = resource.ParseQuantity(config.Resources.Memory); err != nil {
		return config, fmt.Errorf("invalid memory value %v", config.Resources.Memory)
	}
	if _, err = resource.ParseQuantity(config.Resources.Pods); err != nil {
		return config, fmt.Errorf("invalid pods value %v", config.Resources.Pods)
	}
	if _, err = resource.ParseQuantity(config.Resources.CPU); err != nil {
		return config, fmt.Errorf("invalid CPU value %v", config.Resources.CPU)
	}
	if _, err = resource.ParseQuantity(config.Resources.Memory); err != nil {
		return config, fmt.Errorf("invalid memory value %v", config.Resources.Memory)
	}
	if _, err = resource.ParseQuantity(config.Resources.Pods); err != nil {
		return config, fmt.Errorf("invalid pods value %v", config.Resources.Pods)
	}
	if config.Resources.EphemeralStorage != "" {
		if _, err = resource.ParseQuantity(config.Resources.EphemeralStorage); err != nil {
			return config, fmt.Errorf("invalid ephemeral storage value %v", config.Resources.EphemeralStorage)
		}
	}
	for _, accelerator := range config.Resources.Accelerators {
		if _, err = resource.ParseQuantity(accelerator.Available); err != nil {
			return config, fmt.Errorf("invalid value for accelerator %v (model: %v): %v", accelerator.ResourceType, accelerator.Model, err)
		}
	}

	return config, nil
}

// GetNode return the Node information at the initiation of a virtual node
func (p *Provider) GetNode() *v1.Node {
	return p.node
}

// NotifyNodeStatus runs once at initiation time and set the function to be used for node change notification (native of vk)
// it also starts a go routine for continously checking the node status and availability
func (p *Provider) NotifyNodeStatus(ctx context.Context, f func(*v1.Node)) {
	p.onNodeChangeCallback = f
	go p.nodeUpdate(ctx)
}

// nodeUpdate continously checks for node status and availability
func (p *Provider) nodeUpdate(ctx context.Context) {
	t := time.NewTimer(5 * time.Second)
	if !t.Stop() {
		<-t.C
	}

	log.G(ctx).Info("nodeLoop")

	if p.config.VKTokenFile != "" {
		_, err := os.ReadFile(p.config.VKTokenFile) // just pass the file name
		if err != nil {
			log.G(context.Background()).Fatal(err)
		}
	}

	for {
		t.Reset(30 * time.Second)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
		_, code, respBody, err := PingInterLink(ctx, p.config)
		// Any 2xx means the API is healthy, like everywhere else. PingInterLink
		// reports -1 both when the API could not be reached and when it answered
		// outside 2xx, so this check covers the two cases without telling them
		// apart; respBody below carries whatever the API said in the latter.
		if err != nil || !types.IsSuccessStatus(code) {
			// Use custom condition with InterLink status information
			errorMsg := fmt.Sprintf("Ping failed with code %d", code)
			if err != nil {
				errorMsg = fmt.Sprintf("Ping failed: %v", err)
			}
			if respBody != "" {
				errorMsg = fmt.Sprintf("%s. Response: %s", errorMsg, respBody)
			}
			p.node.Status.Conditions = NodeConditionWithInterlink(false, v1.ConditionFalse, "InterlinkPingFailed", errorMsg)

			// Also store in annotation for backwards compatibility
			if p.node.Annotations == nil {
				p.node.Annotations = make(map[string]string)
			}
			p.node.Annotations["interlink.virtual-kubelet.io/ping-response"] = ""
			p.onNodeChangeCallback(p.node)
			log.G(ctx).Error("Ping Failed with exit code: ", code)
			log.G(ctx).Error("Error: ", err)
		} else {
			// Use custom condition with InterLink status information
			successMsg := fmt.Sprintf("Ping successful with code %d", code)
			if respBody != "" {
				successMsg = fmt.Sprintf("%s. Response: %s", successMsg, respBody)
			}
			p.node.Status.Conditions = NodeConditionWithInterlink(true, v1.ConditionTrue, "InterlinkPingSuccessful", successMsg)

			// Also store in annotation for backwards compatibility
			if p.node.Annotations == nil {
				p.node.Annotations = make(map[string]string)
			}
			p.node.Annotations["interlink.virtual-kubelet.io/ping-response"] = respBody

			// Try to parse the response body for optional resource update information
			if respBody != "" {
				var pingResp types.PingResponse
				if err := json.Unmarshal([]byte(respBody), &pingResp); err == nil {
					if pingResp.Resources != nil {
						p.updateNodeResources(ctx, pingResp.Resources)
					}
					if pingResp.Taints != nil {
						p.updateNodeTaints(ctx, pingResp.Taints)
					}
				}
			}

			log.G(ctx).Info("Ping succeeded with exit code: ", code)
			p.onNodeChangeCallback(p.node)
		}
		log.G(ctx).Info("endNodeLoop")
	}
}

// Ping the kubelet from the cluster, this will always be ok by design probably
func (p *Provider) Ping(_ context.Context) error {
	return nil
}

// updateNodeResources updates the node's Capacity and Allocatable based on the resource
// information reported by the plugin in a ping response. Only fields explicitly set in
// the response are updated; omitted fields retain their current values.
func (p *Provider) updateNodeResources(ctx context.Context, resources *types.ResourcesResponse) {
	if resources == nil {
		return
	}

	capacity := p.node.Status.Capacity
	allocatable := p.node.Status.Allocatable

	p.updateComputeResource(ctx, v1.ResourceCPU, "CPU", resources.CPU)
	p.updateComputeResource(ctx, v1.ResourceMemory, "memory", resources.Memory)

	if resources.Pods != "" {
		q, err := resource.ParseQuantity(resources.Pods)
		switch {
		case err != nil:
			log.G(ctx).Warnf("Invalid pods value %q in ping response: %v", resources.Pods, err)
		case !isNonNegativeIntegerQuantity(q):
			log.G(ctx).Warnf("Invalid pods value %q in ping response: must be a non-negative integer quantity", resources.Pods)
		default:
			capacity[v1.ResourcePods] = q
			allocatable[v1.ResourcePods] = q
			log.G(ctx).Infof("Updated node pods capacity to %s", resources.Pods)
		}
	}

	for _, acc := range resources.Accelerators {
		if acc.ResourceType == "" {
			log.G(ctx).Warn("Skipping accelerator with empty resourceType in ping response")
			continue
		}
		q, err := resource.ParseQuantity(acc.Available)
		if err != nil {
			log.G(ctx).Warnf("Invalid quantity %q for accelerator %q in ping response: %v", acc.Available, acc.ResourceType, err)
			continue
		}
		if !isNonNegativeIntegerQuantity(q) {
			log.G(ctx).Warnf("Invalid quantity %q for accelerator %q in ping response: must be a non-negative integer quantity", acc.Available, acc.ResourceType)
			continue
		}
		rName := v1.ResourceName(acc.ResourceType)
		capacity[rName] = q
		allocatable[rName] = q
		log.G(ctx).Infof("Updated node accelerator %s capacity to %s", acc.ResourceType, acc.Available)
	}
}

// updateComputeResource sets the node capacity of a CPU or memory resource
// from a ping response. An empty value means the plugin doesn't know it. Zero
// or negative values are ignored too, since advertising them would leave the
// node with no room for any pod.
func (p *Provider) updateComputeResource(ctx context.Context, name v1.ResourceName, desc, value string) {
	if value == "" {
		return
	}

	q, err := resource.ParseQuantity(value)
	switch {
	case err != nil:
		log.G(ctx).Warnf("Invalid %s value %q in ping response: %v", desc, value, err)
	case q.Sign() <= 0:
		current := p.node.Status.Capacity[name]
		log.G(ctx).Warnf("Ignoring %s value %q in ping response: must be positive, keeping the current capacity of %s. A plugin that can't tell its capacity should leave the field out", desc, value, current.String())
	default:
		p.node.Status.Capacity[name] = q
		p.node.Status.Allocatable[name] = q
		log.G(ctx).Infof("Updated node %s capacity to %s", desc, value)
	}
}

func isNonNegativeIntegerQuantity(q resource.Quantity) bool {
	if q.Sign() < 0 {
		return false
	}

	_, ok := q.AsInt64()
	return ok
}

// updateNodeTaints replaces the node's non-system taints with the taints reported by the
// plugin in a ping response. The system taint "virtual-node.interlink/no-schedule" is always
// preserved regardless of the plugin-provided list. An empty slice clears all plugin-managed taints.
// Unknown taint effects default to NoSchedule (same behaviour as config-based taints) with a warning.
func (p *Provider) updateNodeTaints(ctx context.Context, taints *[]types.TaintResponse) {
	if taints == nil {
		return
	}

	// Collect system taints that must always be present.
	systemTaints := []v1.Taint{}
	for _, t := range p.node.Spec.Taints {
		if t.Key == virtualNodeNoScheduleTaint {
			systemTaints = append(systemTaints, t)
		}
	}

	newTaints := systemTaints
	for _, t := range *taints {
		if t.Key == "" {
			log.G(ctx).Warn("Skipping taint with empty key in ping response")
			continue
		}
		if t.Key == virtualNodeNoScheduleTaint {
			log.G(ctx).Warnf("Skipping system taint key %q in ping response", virtualNodeNoScheduleTaint)
			continue
		}

		var effect v1.TaintEffect
		switch t.Effect {
		case "NoSchedule":
			effect = v1.TaintEffectNoSchedule
		case "PreferNoSchedule":
			effect = v1.TaintEffectPreferNoSchedule
		case "NoExecute":
			effect = v1.TaintEffectNoExecute
		default:
			effect = v1.TaintEffectNoSchedule
			log.G(ctx).Warnf("Unknown taint effect %q for key %q in ping response, defaulting to NoSchedule", t.Effect, t.Key)
		}

		newTaints = append(newTaints, v1.Taint{
			Key:    t.Key,
			Value:  t.Value,
			Effect: effect,
		})
		log.G(ctx).Infof("Adding taint key=%q value=%q effect=%q from ping response", t.Key, t.Value, t.Effect)
	}

	p.node.Spec.Taints = newTaints
}

// hasExposedPorts checks if any container in the pod has exposed ports
func hasExposedPorts(pod *v1.Pod) bool {
	for _, container := range pod.Spec.Containers {
		if len(container.Ports) > 0 {
			return true
		}
	}
	for _, container := range pod.Spec.InitContainers {
		if len(container.Ports) > 0 {
			return true
		}
	}
	return false
}

// generateRandomPassword creates a random password for the wstunnel
func generateRandomPassword() string {
	bytes := make([]byte, 16)
	if _, err := rand.Read(bytes); err != nil {
		// Fallback to time-based random source if crypto/rand fails
		source := mathrand.NewSource(time.Now().UnixNano())
		rng := mathrand.New(source)
		for i := range bytes {
			bytes[i] = byte(rng.Intn(256))
		}
	}
	return hex.EncodeToString(bytes)
}

func copyPodLabelsAndAnnotations(pod *v1.Pod) (map[string]string, map[string]string) {
	// Copy labels
	labels := make(map[string]string)
	if pod.Labels != nil {
		for k, v := range pod.Labels {
			labels[k] = v
		}
	}

	annotations := make(map[string]string)
	if pod.Annotations != nil {
		for k, v := range pod.Annotations {
			if strings.HasPrefix(k, "slurm-job.vk.io/") {
				continue
			}

			if k == "sidecar.istio.io/rewriteAppHTTPProbers" {
				continue
			}

			if k == "sidecar.istio.io/status" {
				continue
			}

			annotations[k] = v

		}
	}

	return labels, annotations
}

// createShadowPod creates shadow infrastructure from template for containers with exposed ports
func (p *Provider) createShadowPod(ctx context.Context, originalPod *v1.Pod) (*v1.Pod, *ShadowTemplateData, error) {
	log.G(ctx).Infof("Creating shadow infrastructure for %s/%s with exposed ports", originalPod.Namespace, originalPod.Name)

	// If not exists, create the namespace for the shadow
	if originalPod.Namespace == "" {
		return nil, nil, fmt.Errorf("pod namespace is empty")
	}

	identity, err := computeShadowResourceIdentity(originalPod)
	if err != nil {
		return nil, nil, err
	}
	if isShadowSameNamespace(originalPod) {
		log.G(ctx).Infof("Request from outside configuration detected. Using original pod namespace: %s", identity.Namespace)
	}
	log.G(ctx).Infof("Computed resource names - base: %s, namespace: %s", identity.Name, identity.Namespace)

	_, err = p.clientSet.CoreV1().Namespaces().Get(ctx, identity.Namespace, metav1.GetOptions{})
	if err != nil {
		if !apierrors.IsNotFound(err) {
			return nil, nil, fmt.Errorf("failed to get shadow namespace %s: %w", identity.Namespace, err)
		}
		// Create the namespace if it doesn't exist
		ns := &v1.Namespace{
			ObjectMeta: metav1.ObjectMeta{
				Name: identity.Namespace,
			},
		}
		_, err = p.clientSet.CoreV1().Namespaces().Create(ctx, ns, metav1.CreateOptions{})
		if err != nil {
			return nil, nil, fmt.Errorf("failed to create shadow namespace %s: %w", identity.Namespace, err)
		}
		log.G(ctx).Infof("Created shadow namespace %s", identity.Namespace)
	}

	// Reuse existing random path prefix if the Deployment already exists, otherwise generate it once
	pathPrefix := ""
	if dep, err := p.clientSet.AppsV1().Deployments(identity.Namespace).Get(ctx, identity.Name, metav1.GetOptions{}); err == nil {
		if dep.Spec.Template.Annotations != nil {
			if v, ok := dep.Spec.Template.Annotations["interlink.eu/wstunnel-path-prefix"]; ok && strings.TrimSpace(v) != "" {
				pathPrefix = v
			}
		}
	}
	if pathPrefix == "" {
		pathPrefix = generateRandomPassword()
	}

	// log the path prefix
	log.G(ctx).Infof("Using wstunnel path prefix %s for %s/%s", pathPrefix, originalPod.Namespace, originalPod.Name)

	// The remote node is unknown at this point - the job has not been submitted, let
	// alone scheduled - so publish an empty ConfigMap the shadow can already mount.
	if err := p.resetShadowNodeConfigMap(ctx, identity); err != nil {
		return nil, nil, err
	}

	keptOnly := !p.hasTunnelShadow(originalPod)
	if p.isSSHShadow() && !keptOnly {
		if err := p.replicateShadowCredentials(ctx, identity); err != nil {
			return nil, nil, err
		}
	}

	localContainers := getLocalContainers(originalPod)
	localInitContainers := getLocalInitContainers(originalPod)

	podLabels, podAnnotations := copyPodLabelsAndAnnotations(originalPod)
	log.G(ctx).Infof("Copied %d labels and %d annotations from original pod to shadow pod", len(podLabels), len(podAnnotations))

	exposedPorts := shadowPortMappings(originalPod)

	fullMeshEnabledForPod := p.config.Network.FullMesh && !isMeshNetworkingDisabled(originalPod)
	templateData := ShadowTemplateData{
		Name:                 identity.Name,
		Namespace:            identity.Namespace,
		RandomPassword:       pathPrefix,
		ExposedPorts:         exposedPorts,
		ReadinessPort:        firstTCPPort(exposedPorts),
		WildcardDNS:          p.config.Network.WildcardDNS,
		LocalContainers:      localContainers,
		LocalInitContainers:  localInitContainers,
		Volumes:              extractVolumesForLocalContainers(originalPod),
		PodLabels:            podLabels,
		PodAnnotations:       podAnnotations,
		PodUID:               string(originalPod.UID),
		IngressTLS:           p.config.Network.IngressTLS,
		IngressClusterIssuer: p.config.Network.IngressClusterIssuer,
		FullMesh:             fullMeshEnabledForPod,
		KeptOnly:             keptOnly,
		PauseImage:           p.shadowPauseImage(),
		PauseName:            shadowPauseName(localInitContainers),
		OwnerUID:             identity.OwnerUID,
		OwnerPod:             identity.ownerPod(),
		NodeConfigMap:        shadowNodeConfigMapName(identity.Name),
		NodeNameKey:          shadowNodeNameKey,
		SocketDirKey:         shadowSocketDirKey,
		NeedsSocketDir:       hasSocketPorts(exposedPorts),
		SSH:                  p.config.Network.SSH,
		SSHNodeWaitSeconds:   p.sshNodeWaitSeconds(),
	}

	if p.isSSHShadow() {
		warnOnUDPPorts(ctx, templateData.ExposedPorts)
		if p.reverseRequested(originalPod) {
			reverse, err := parseReverseTunnel(originalPod, p.config.Network.SSH.Reverse)
			if err != nil {
				return nil, nil, err
			}
			templateData.Reverse = reverse
			templateData.NeedsSocketDir = true
			if reverse.SocksPort != 0 {
				p.warnSocksProxy(ctx, originalPod, reverse.SocksPort)
			}
		}
	}

	log.G(ctx).Debugf("LocalInitContainers count: %d", len(templateData.LocalInitContainers))
	if len(templateData.LocalInitContainers) > 0 {
		for _, c := range templateData.LocalInitContainers {
			log.G(ctx).Debugf("LocalInitContainer name: %s, image: %s", c.Name, c.Image)
		}
	}

	// if full mesh in the configuration is set to true and not disabled per-pod
	if fullMeshEnabledForPod {
		if err := p.setupWireGuardConfig(ctx, originalPod, &templateData); err != nil {
			return nil, nil, err
		}
	}

	manifestYAML, err := p.executeShadowTemplate(ctx, templateData)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to execute shadow template: %w", err)
	}

	createdPod, err := p.applyShadowManifests(ctx, manifestYAML, &templateData)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to apply shadow manifests: %w", err)
	}

	log.G(ctx).Infof("Created shadow infrastructure for %s/%s", originalPod.Namespace, originalPod.Name)
	return createdPod, &templateData, nil
}

// setupWireGuardConfig populates WireGuard-related fields on templateData using annotations from the original pod.
func (p *Provider) setupWireGuardConfig(ctx context.Context, originalPod *v1.Pod, templateData *ShadowTemplateData) error {
	wgMTU := 1280
	if v := strings.TrimSpace(originalPod.Annotations[annWGMTU]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n > 0 {
			wgMTU = n
		}
	}
	keepalive := 25
	if v := strings.TrimSpace(originalPod.Annotations[annWgKeepaliveSeconds]); v != "" {
		if n, err := strconv.Atoi(v); err == nil && n >= 0 {
			keepalive = n
		}
	}

	serverPriv := strings.TrimSpace(originalPod.Annotations[annWGPrivateKey])
	if serverPriv == "" {
		priv, pub, err := generateWGKeypair()
		if err != nil {
			return fmt.Errorf("generate server WG keypair: %w", err)
		}
		serverPriv = priv
		log.G(ctx).Infof("[WG] Generated SERVER keypair for %s/%s: public=%s",
			originalPod.Namespace, originalPod.Name, pub)
	}

	clientPub := strings.TrimSpace(originalPod.Annotations[annWGPeerPublicKey])
	var generatedClientPriv string
	if clientPub == "" {
		cPriv, cPub, err := generateWGKeypair()
		if err != nil {
			return fmt.Errorf("generate client WG keypair: %w", err)
		}
		clientPub = cPub
		generatedClientPriv = cPriv
		log.G(ctx).Infof("[WG] Generated CLIENT keypair for %s/%s: public=%s private=%s",
			originalPod.Namespace, originalPod.Name, cPub, cPriv)
	} else {
		if _, err := base64.StdEncoding.DecodeString(clientPub); err != nil {
			return fmt.Errorf("invalid client public key (base64): %w", err)
		}
	}

	templateData.WGPrivateKey = serverPriv
	templateData.ClientPublicKey = clientPub
	templateData.WGMTU = wgMTU
	templateData.KeepaliveSecs = keepalive
	templateData.ClientPrivateKey = generatedClientPriv

	if templateData.WGPrivateKey == "" || templateData.ClientPublicKey == "" {
		return fmt.Errorf("wireguard keys missing: set %q and %q annotations on pod %s/%s",
			annWGPrivateKey, annWGPeerPublicKey, originalPod.Namespace, originalPod.Name)
	}
	return nil
}

// mergeMaps merges source map into destination map, with destination values taking precedence
func mergeMaps(dst, src map[string]string) map[string]string {
	if dst == nil {
		dst = make(map[string]string)
	}
	for k, v := range src {
		// Only add if key doesn't exist in destination
		if _, exists := dst[k]; !exists {
			dst[k] = v
		}
	}
	return dst
}

// executeShadowTemplate loads and executes the shadow template
func (p *Provider) executeShadowTemplate(ctx context.Context, data ShadowTemplateData) (string, error) {
	var templateContent string

	// A custom template describes a tunnel, which a KeptOnly shadow does not have.
	if data.KeptOnly {
		content, err := defaultShadowTemplates.ReadFile("templates/shadow-kept-template.yaml")
		if err != nil {
			return "", fmt.Errorf("failed to read embedded template: %w", err)
		}
		templateContent = string(content)
	} else if p.config.Network.WstunnelTemplatePath != "" {
		content, err := os.ReadFile(p.config.Network.WstunnelTemplatePath)
		if err != nil {
			log.G(ctx).Warningf("Failed to read custom template from %s: %v, using default", p.config.Network.WstunnelTemplatePath, err)
		} else {
			templateContent = string(content)
		}
	}

	// Fall back to embedded template
	if templateContent == "" {
		templatePath := "templates/wstunnel-template.yaml"
		switch {
		case p.isSSHShadow():
			templatePath = "templates/shadow-ssh-template.yaml"
		case data.FullMesh:
			templatePath = "templates/wstunnel-wireguard-template.yaml"
		}
		content, err := defaultShadowTemplates.ReadFile(templatePath)
		if err != nil {
			return "", fmt.Errorf("failed to read embedded template: %w", err)
		}
		templateContent = string(content)
	}

	// Parse and execute template
	tmpl, err := template.New("shadow").Parse(templateContent)
	if err != nil {
		return "", fmt.Errorf("failed to parse template: %w", err)
	}

	var buf bytes.Buffer
	if err := tmpl.Execute(&buf, data); err != nil {
		return "", fmt.Errorf("failed to execute template: %w", err)
	}

	return buf.String(), nil
}

// mergeVolumes merges volumes by name, avoiding duplicates.
func mergeVolumes(dst []v1.Volume, add []v1.Volume) []v1.Volume {
	if len(add) == 0 {
		return dst
	}
	existing := make(map[string]struct{}, len(dst))
	for _, v := range dst {
		existing[v.Name] = struct{}{}
	}
	for _, v := range add {
		if _, ok := existing[v.Name]; ok {
			continue
		}
		dst = append(dst, v)
		existing[v.Name] = struct{}{}
	}
	return dst
}

// prependContainers prepends containers to dst, skipping duplicates by name.
func prependContainers(dst []v1.Container, add []v1.Container) []v1.Container {
	if len(add) == 0 {
		return dst
	}
	existing := make(map[string]struct{}, len(dst))
	for _, c := range dst {
		existing[c.Name] = struct{}{}
	}
	out := make([]v1.Container, 0, len(add)+len(dst))
	for _, c := range add {
		if _, ok := existing[c.Name]; ok {
			continue
		}
		out = append(out, c)
	}
	return append(out, dst...)
}

// applyOrUpdateDeployment creates or updates a Deployment, returning its name and namespace.
func (p *Provider) applyOrUpdateDeployment(ctx context.Context, o *appsv1.Deployment, td *ShadowTemplateData) (string, string, error) {
	if td != nil {
		ps := &o.Spec.Template.Spec
		ps.Volumes = mergeVolumes(ps.Volumes, td.Volumes)
		ps.InitContainers = prependContainers(ps.InitContainers, td.LocalInitContainers)
		ps.Containers = prependContainers(ps.Containers, td.LocalContainers)
		if o.Spec.Template.Labels == nil {
			o.Spec.Template.Labels = make(map[string]string)
		}
		if o.Spec.Template.Annotations == nil {
			o.Spec.Template.Annotations = make(map[string]string)
		}
		o.Spec.Template.Labels = mergeMaps(o.Spec.Template.Labels, td.PodLabels)
		o.Spec.Template.Annotations = mergeMaps(o.Spec.Template.Annotations, td.PodAnnotations)
		// Set here rather than in the templates, so that a custom template carries it too.
		o.Spec.Template.Labels[shadowOfLabel] = td.PodUID
		log.G(ctx).Infof("Shadow pod will inherit %d labels and %d annotations from original pod",
			len(td.PodLabels), len(td.PodAnnotations))
	}
	deployment, err := p.clientSet.AppsV1().Deployments(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return "", o.Namespace, fmt.Errorf("failed to create deployment: %w", err)
		}
		log.G(ctx).Infof("Deployment %s/%s already exists, updating", o.Namespace, o.Name)
		existing, getErr := p.clientSet.AppsV1().Deployments(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if getErr != nil {
			return "", o.Namespace, fmt.Errorf("failed to get existing deployment: %w", getErr)
		}
		o.ResourceVersion = existing.ResourceVersion
		o.UID = existing.UID
		deployment, err = p.clientSet.AppsV1().Deployments(o.Namespace).Update(ctx, o, metav1.UpdateOptions{})
		if err != nil {
			return "", o.Namespace, fmt.Errorf("failed to update existing deployment: %w", err)
		}
		log.G(ctx).Infof("Updated deployment %s/%s", deployment.Namespace, deployment.Name)
	} else {
		log.G(ctx).Infof("Created deployment %s/%s", deployment.Namespace, deployment.Name)
	}
	return deployment.Name, deployment.Namespace, nil
}

// applyOrUpdateService creates or updates a Service.
func (p *Provider) applyOrUpdateService(ctx context.Context, o *v1.Service) error {
	_, err := p.clientSet.CoreV1().Services(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create service: %w", err)
		}
		log.G(ctx).Infof("Service %s/%s already exists, updating", o.Namespace, o.Name)
		existing, getErr := p.clientSet.CoreV1().Services(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("failed to get existing service: %w", getErr)
		}
		o.ResourceVersion = existing.ResourceVersion
		o.UID = existing.UID
		o.Spec.ClusterIP = existing.Spec.ClusterIP
		if _, err = p.clientSet.CoreV1().Services(o.Namespace).Update(ctx, o, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("failed to update existing service: %w", err)
		}
		log.G(ctx).Infof("Updated service %s/%s", o.Namespace, o.Name)
	} else {
		log.G(ctx).Infof("Created service %s/%s", o.Namespace, o.Name)
	}
	return nil
}

// applyOrUpdateIngress creates or updates an Ingress.
func (p *Provider) applyOrUpdateIngress(ctx context.Context, o *networkingv1.Ingress) error {
	_, err := p.clientSet.NetworkingV1().Ingresses(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create ingress: %w", err)
		}
		log.G(ctx).Infof("Ingress %s/%s already exists, updating", o.Namespace, o.Name)
		existing, getErr := p.clientSet.NetworkingV1().Ingresses(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("failed to get existing ingress: %w", getErr)
		}
		o.ResourceVersion = existing.ResourceVersion
		o.UID = existing.UID
		if _, err = p.clientSet.NetworkingV1().Ingresses(o.Namespace).Update(ctx, o, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("failed to update existing ingress: %w", err)
		}
		log.G(ctx).Infof("Updated ingress %s/%s", o.Namespace, o.Name)
	} else {
		log.G(ctx).Infof("Created ingress %s/%s", o.Namespace, o.Name)
	}
	return nil
}

// applyOrUpdateHTTPRoute creates or updates a Gateway API HTTPRoute.
func (p *Provider) applyOrUpdateHTTPRoute(ctx context.Context, o *gwv1.HTTPRoute) error {
	if p.gwClientSet == nil {
		return fmt.Errorf("gateway API client is not initialised")
	}
	routes := p.gwClientSet.GatewayV1().HTTPRoutes(o.Namespace)
	_, err := routes.Create(ctx, o, metav1.CreateOptions{})
	if err == nil {
		log.G(ctx).Infof("Created httproute %s/%s", o.Namespace, o.Name)
		return nil
	}
	if !apierrors.IsAlreadyExists(err) {
		return fmt.Errorf("failed to create httproute: %w", err)
	}
	log.G(ctx).Infof("HTTPRoute %s/%s already exists, updating", o.Namespace, o.Name)
	existing, getErr := routes.Get(ctx, o.Name, metav1.GetOptions{})
	if getErr != nil {
		return fmt.Errorf("failed to get existing httproute: %w", getErr)
	}
	o.ResourceVersion = existing.ResourceVersion
	o.UID = existing.UID
	if _, err = routes.Update(ctx, o, metav1.UpdateOptions{}); err != nil {
		return fmt.Errorf("failed to update existing httproute: %w", err)
	}
	log.G(ctx).Infof("Updated httproute %s/%s", o.Namespace, o.Name)
	return nil
}

// applyOrUpdateConfigMap creates or updates a ConfigMap.
func (p *Provider) applyOrUpdateConfigMap(ctx context.Context, o *v1.ConfigMap) error {
	_, err := p.clientSet.CoreV1().ConfigMaps(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create configmap: %w", err)
		}
		log.G(ctx).Infof("ConfigMap %s/%s already exists, updating", o.Namespace, o.Name)
		existing, getErr := p.clientSet.CoreV1().ConfigMaps(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("failed to get existing configmap: %w", getErr)
		}
		o.ResourceVersion = existing.ResourceVersion
		o.UID = existing.UID
		if _, err = p.clientSet.CoreV1().ConfigMaps(o.Namespace).Update(ctx, o, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("failed to update existing configmap: %w", err)
		}
		log.G(ctx).Infof("Updated configmap %s/%s", o.Namespace, o.Name)
	} else {
		log.G(ctx).Infof("Created configmap %s/%s", o.Namespace, o.Name)
	}
	return nil
}

// applyOrUpdateSecret creates or updates a Secret.
func (p *Provider) applyOrUpdateSecret(ctx context.Context, o *v1.Secret) error {
	_, err := p.clientSet.CoreV1().Secrets(o.Namespace).Create(ctx, o, metav1.CreateOptions{})
	if err != nil {
		if !apierrors.IsAlreadyExists(err) {
			return fmt.Errorf("failed to create secret: %w", err)
		}
		log.G(ctx).Infof("Secret %s/%s already exists, updating", o.Namespace, o.Name)
		existing, getErr := p.clientSet.CoreV1().Secrets(o.Namespace).Get(ctx, o.Name, metav1.GetOptions{})
		if getErr != nil {
			return fmt.Errorf("failed to get existing secret: %w", getErr)
		}
		o.ResourceVersion = existing.ResourceVersion
		o.UID = existing.UID
		if _, err = p.clientSet.CoreV1().Secrets(o.Namespace).Update(ctx, o, metav1.UpdateOptions{}); err != nil {
			return fmt.Errorf("failed to update existing secret: %w", err)
		}
		log.G(ctx).Infof("Updated secret %s/%s", o.Namespace, o.Name)
	} else {
		log.G(ctx).Infof("Created secret %s/%s", o.Namespace, o.Name)
	}
	return nil
}

// applyShadowManifests applies the generated manifests and returns the first created pod
func (p *Provider) applyShadowManifests(ctx context.Context, manifestYAML string, td *ShadowTemplateData) (*v1.Pod, error) {
	deploymentName, namespace, err := p.applyShadowObjects(ctx, manifestYAML, td)
	if err != nil {
		return nil, err
	}
	if deploymentName != "" {
		podUID := ""
		if td != nil {
			podUID = td.PodUID
		}
		return p.waitForDeploymentPod(ctx, deploymentName, namespace, podUID)
	}

	return nil, fmt.Errorf("no deployment found in manifests")
}

// applyShadowObjects creates or updates the objects of the shadow manifests and returns
// the name and namespace of its Deployment. It holds the shadow's lock meanwhile, so the
// cleanup of a deleted pod with the same name never runs in between.
func (p *Provider) applyShadowObjects(ctx context.Context, manifestYAML string, td *ShadowTemplateData) (string, string, error) {
	if td != nil {
		defer p.lockShadow(td.Namespace, td.Name)()
	}
	resources := strings.Split(manifestYAML, "---")
	decoder := serializer.NewCodecFactory(scheme.Scheme).UniversalDeserializer()
	var deploymentName string
	var namespace string
	var createdResources []string

	for _, resource := range resources {
		resource = strings.TrimSpace(resource)
		if resource == "" {
			continue
		}

		obj, _, err := decoder.Decode([]byte(resource), nil, nil)
		if err != nil {
			log.G(ctx).Warningf("Failed to decode resource: %v", err)
			continue
		}
		if meta, ok := obj.(metav1.Object); ok && td != nil {
			stampShadowOwner(meta, td.OwnerUID, td.OwnerPod)
		}

		switch o := obj.(type) {
		case *appsv1.Deployment:
			name, ns, err := p.applyOrUpdateDeployment(ctx, o, td)
			if err != nil {
				p.cleanupPartialShadowResources(ctx, createdResources, o.Namespace)
				return "", "", err
			}
			deploymentName = name
			namespace = ns
			createdResources = append(createdResources, "deployment:"+name)

		case *v1.Service:
			if err := p.applyOrUpdateService(ctx, o); err != nil {
				p.cleanupPartialShadowResources(ctx, createdResources, o.Namespace)
				return "", "", err
			}
			createdResources = append(createdResources, "service:"+o.Name)

		case *networkingv1.Ingress:
			if err := p.applyOrUpdateIngress(ctx, o); err != nil {
				p.cleanupPartialShadowResources(ctx, createdResources, o.Namespace)
				return "", "", err
			}
			createdResources = append(createdResources, "ingress:"+o.Name)
		
                 case *gwv1.HTTPRoute:
			if err := p.applyOrUpdateHTTPRoute(ctx, o); err != nil {
				p.cleanupPartialShadowResources(ctx, createdResources, o.Namespace)
				return "", "", err
			}
			createdResources = append(createdResources, "httproute:"+o.Name)

		case *v1.ConfigMap:
			if err := p.applyOrUpdateConfigMap(ctx, o); err != nil {
				p.cleanupPartialShadowResources(ctx, createdResources, o.Namespace)
				return "", "", err
			}
			createdResources = append(createdResources, "configmap:"+o.Name)

		case *v1.Secret:
			if err := p.applyOrUpdateSecret(ctx, o); err != nil {
				p.cleanupPartialShadowResources(ctx, createdResources, o.Namespace)
				return "", "", err
			}
			createdResources = append(createdResources, "secret:"+o.Name)

		default:
			log.G(ctx).Warningf("Unsupported resource type: %T", obj)
		}
	}

	return deploymentName, namespace, nil
}

// waitForDeploymentPod waits for a deployment to create a pod and returns it.
//
// A pod recreated under the same name (a StatefulSet replica) gets a Deployment with the
// same name and pod selector as the one just deleted, and the garbage collector
// removes that one's pods asynchronously. Pods that are terminating, or older
// than the current Deployment, belong to the previous one and are skipped. So are
// pods labelled for another pod than podUID: when the recreated pod takes the
// Deployment over in place, the previous pod's shadow pod is newer than it.
func (p *Provider) waitForDeploymentPod(ctx context.Context, deploymentName, namespace, podUID string) (*v1.Pod, error) {
	timeout := 30 * time.Second
	start := time.Now()

	for time.Since(start) < timeout {
		deployment, err := p.clientSet.AppsV1().Deployments(namespace).Get(ctx, deploymentName, metav1.GetOptions{})
		if err != nil {
			log.G(ctx).Warningf("Failed to get deployment %s: %v", deploymentName, err)
			time.Sleep(1 * time.Second)
			continue
		}

		pods, err := p.clientSet.CoreV1().Pods(namespace).List(ctx, metav1.ListOptions{
			LabelSelector: fmt.Sprintf("app.kubernetes.io/component=%s", deploymentName),
		})
		if err != nil {
			log.G(ctx).Warningf("Failed to list pods for deployment %s: %v", deploymentName, err)
			time.Sleep(1 * time.Second)
			continue
		}

		for i := range pods.Items {
			pod := &pods.Items[i]
			if pod.DeletionTimestamp != nil || pod.CreationTimestamp.Before(&deployment.CreationTimestamp) {
				continue
			}
			if !isShadowPodOf(pod, podUID) {
				continue
			}
			return pod, nil
		}

		time.Sleep(1 * time.Second)
	}

	return nil, fmt.Errorf("no pod found for deployment %s within timeout", deploymentName)
}

// cleanupShadowResources removes the shadow resources of the pod identity names. A
// resource stamped with another pod's UID is left alone: it belongs to a pod recreated
// under the same name, whose shadow can exist before this pod's cleanup runs. The
// shadow's lock keeps that shadow from being applied while the cleanup runs.
func (p *Provider) cleanupShadowResources(ctx context.Context, identity shadowResourceIdentity) {
	shadowName, namespace := identity.Name, identity.Namespace
	defer p.lockShadow(namespace, shadowName)()
	log.G(ctx).Infof("Cleaning up shadow resources for %s/%s", namespace, shadowName)

	deployments := p.clientSet.AppsV1().Deployments(namespace)
	p.deleteOwnedShadowResource(ctx, identity, "deployment", shadowName,
		func(name string) (metav1.Object, error) { return deployments.Get(ctx, name, metav1.GetOptions{}) },
		func(name string, opts metav1.DeleteOptions) error { return deployments.Delete(ctx, name, opts) })

	services := p.clientSet.CoreV1().Services(namespace)
	p.deleteOwnedShadowResource(ctx, identity, "service", shadowName,
		func(name string) (metav1.Object, error) { return services.Get(ctx, name, metav1.GetOptions{}) },
		func(name string, opts metav1.DeleteOptions) error { return services.Delete(ctx, name, opts) })

	ingresses := p.clientSet.NetworkingV1().Ingresses(namespace)
	ingressKept := p.deleteOwnedShadowResource(ctx, identity, "ingress", shadowName,
		func(name string) (metav1.Object, error) { return ingresses.Get(ctx, name, metav1.GetOptions{}) },
		func(name string, opts metav1.DeleteOptions) error { return ingresses.Delete(ctx, name, opts) })

	routeKept := false
	if p.gwClientSet != nil {
		routes := p.gwClientSet.GatewayV1().HTTPRoutes(namespace)
		routeKept = p.deleteOwnedShadowResource(ctx, identity, "httproute", shadowName,
			func(name string) (metav1.Object, error) { return routes.Get(ctx, name, metav1.GetOptions{}) },
			func(name string, opts metav1.DeleteOptions) error { return routes.Delete(ctx, name, opts) })
	}

	configMaps := p.clientSet.CoreV1().ConfigMaps(namespace)
	for _, name := range []string{shadowName + "-wg-config", shadowNodeConfigMapName(shadowName)} {
		p.deleteOwnedShadowResource(ctx, identity, "configmap", name,
			func(name string) (metav1.Object, error) { return configMaps.Get(ctx, name, metav1.GetOptions{}) },
			func(name string, opts metav1.DeleteOptions) error { return configMaps.Delete(ctx, name, opts) })
	}

	// Delete cert-manager-provisioned TLS secret. cert-manager creates it without the
	// owner label, so it goes with its Ingress: kept when another pod's Ingress is.
	if p.config.Network.IngressTLS && !ingressKept {
		secrets := p.clientSet.CoreV1().Secrets(namespace)
		p.deleteOwnedShadowResource(ctx, identity, "secret", shadowName+"-tls",
			func(name string) (metav1.Object, error) { return secrets.Get(ctx, name, metav1.GetOptions{}) },
			func(name string, opts metav1.DeleteOptions) error { return secrets.Delete(ctx, name, opts) })
	}
	// Delete cert-manager-provisioned TLS secret. cert-manager creates it without the
	// owner label, so it goes with its HTTPRoute: kept when another pod's HTTPRoute is.
	if p.config.Network.IngressTLS && !routeKept {
		secrets := p.clientSet.CoreV1().Secrets(namespace)
		p.deleteOwnedShadowResource(ctx, identity, "secret", shadowName+"-tls",
			func(name string) (metav1.Object, error) { return secrets.Get(ctx, name, metav1.GetOptions{}) },
			func(name string, opts metav1.DeleteOptions) error { return secrets.Delete(ctx, name, opts) })
	}
}

// deleteOwnedShadowResource deletes one shadow resource unless it is stamped with a
// pod UID other than identity.OwnerUID, and reports whether it may still serve another
// pod: kept for its owner, changed meanwhile, or left in place by an error. The delete
// is conditional on the UID and resourceVersion that were read, so a replacement or an
// in-place update for a recreated pod made in between is never removed: on a conflict
// the resource is read again and the owner checked again. Unstamped resources (from
// before the stamp existed) are deleted as before.
func (p *Provider) deleteOwnedShadowResource(ctx context.Context, identity shadowResourceIdentity, kind, name string,
	get func(string) (metav1.Object, error), del func(string, metav1.DeleteOptions) error) bool {
	kept := false
	err := retry.RetryOnConflict(retry.DefaultRetry, func() error {
		obj, err := get(name)
		if err != nil {
			return err
		}
		if owner := obj.GetLabels()[shadowOwnerUIDLabel]; owner != "" && identity.OwnerUID != "" && owner != identity.OwnerUID &&
			p.ownerIsCurrentPod(ctx, identity, obj) {
			log.G(ctx).Infof("Keeping shadow %s %s/%s: it belongs to pod UID %s, not %s", kind, identity.Namespace, name, owner, identity.OwnerUID)
			kept = true
			return nil
		}
		uid, resourceVersion := obj.GetUID(), obj.GetResourceVersion()
		return del(name, metav1.DeleteOptions{Preconditions: &metav1.Preconditions{UID: &uid, ResourceVersion: &resourceVersion}})
	})
	switch {
	case err == nil:
		if !kept {
			log.G(ctx).Infof("Successfully deleted shadow %s %s/%s", kind, identity.Namespace, name)
		}
	case apierrors.IsConflict(err):
		log.G(ctx).Warningf("Keeping shadow %s %s/%s: it kept changing while being deleted", kind, identity.Namespace, name)
		kept = true
	case !apierrors.IsNotFound(err):
		// Its owner is unknown, so it may serve another pod.
		log.G(ctx).Warningf("Failed to delete shadow %s %s/%s: %v", kind, identity.Namespace, name, err)
		kept = true
	}
	return kept
}

// lockShadow locks the shadow named name in namespace and returns the unlock function.
// The lock is one of a fixed set, chosen by name, so it is shared with unrelated shadows
// now and then; it only orders a cleanup and an apply within this virtual kubelet.
func (p *Provider) lockShadow(namespace, name string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(namespace + "/" + name))
	mu := &p.shadowLocks[h.Sum32()%uint32(len(p.shadowLocks))]
	mu.Lock()
	return mu.Unlock
}

// stampShadowOwner labels a shadow resource with the UID of the pod it serves and
// annotates it with that pod's namespace/name.
func stampShadowOwner(obj metav1.Object, ownerUID, ownerPod string) {
	if ownerUID == "" {
		return
	}
	labels := obj.GetLabels()
	if labels == nil {
		labels = map[string]string{}
	}
	labels[shadowOwnerUIDLabel] = ownerUID
	obj.SetLabels(labels)
	if ownerPod == "" {
		return
	}
	annotations := obj.GetAnnotations()
	if annotations == nil {
		annotations = map[string]string{}
	}
	annotations[shadowOwnerPodAnnotation] = ownerPod
	obj.SetAnnotations(annotations)
}

// cleanupPartialShadowResources removes specific resources that were created before a failure
func (p *Provider) cleanupPartialShadowResources(ctx context.Context, createdResources []string, namespace string) {
	log.G(ctx).Infof("Cleaning up partial shadow resources in namespace %s", namespace)

	for _, resource := range createdResources {
		parts := strings.Split(resource, ":")
		if len(parts) != 2 {
			continue
		}

		resourceType := parts[0]
		resourceName := parts[1]

		switch resourceType {
		case "deployment":
			err := p.clientSet.AppsV1().Deployments(namespace).Delete(ctx, resourceName, metav1.DeleteOptions{})
			if err != nil {
				log.G(ctx).Warningf("Failed to delete partial deployment %s/%s: %v", namespace, resourceName, err)
			} else {
				log.G(ctx).Infof("Successfully deleted partial deployment %s/%s", namespace, resourceName)
			}
		case "service":
			err := p.clientSet.CoreV1().Services(namespace).Delete(ctx, resourceName, metav1.DeleteOptions{})
			if err != nil {
				log.G(ctx).Warningf("Failed to delete partial service %s/%s: %v", namespace, resourceName, err)
			} else {
				log.G(ctx).Infof("Successfully deleted partial service %s/%s", namespace, resourceName)
			}
		case "ingress":
			err := p.clientSet.NetworkingV1().Ingresses(namespace).Delete(ctx, resourceName, metav1.DeleteOptions{})
			if err != nil {
				log.G(ctx).Warningf("Failed to delete partial ingress %s/%s: %v", namespace, resourceName, err)
			} else {
				log.G(ctx).Infof("Successfully deleted partial ingress %s/%s", namespace, resourceName)
			}
		case "httproute":
			if p.gwClientSet == nil {
				continue
			}
			err := p.gwClientSet.GatewayV1().HTTPRoutes(namespace).Delete(ctx, resourceName, metav1.DeleteOptions{})
			if err != nil && !apierrors.IsNotFound(err) {
				log.G(ctx).Warningf("Failed to delete partial httproute %s/%s: %v", namespace, resourceName, err)
			} else {
				log.G(ctx).Infof("Successfully deleted partial httproute %s/%s", namespace, resourceName)
			}
		case "configmap":
			err := p.clientSet.CoreV1().ConfigMaps(namespace).Delete(ctx, resourceName, metav1.DeleteOptions{})
			if err != nil {
				log.G(ctx).Warningf("Failed to delete partial configmap %s/%s: %v", namespace, resourceName, err)
			} else {
				log.G(ctx).Infof("Successfully deleted partial configmap %s/%s", namespace, resourceName)
			}
		case "secret":
			err := p.clientSet.CoreV1().Secrets(namespace).Delete(ctx, resourceName, metav1.DeleteOptions{})
			if err != nil {
				log.G(ctx).Warningf("Failed to delete partial secret %s/%s: %v", namespace, resourceName, err)
			} else {
				log.G(ctx).Infof("Successfully deleted partial secret %s/%s", namespace, resourceName)
			}

		}
	}
}

// extractPortMappings extracts port mappings for the template
func extractPortMappings(pod *v1.Pod) []PortMapping {
	// Keep the ports in the order they're declared so the rendered shadow manifests, and the
	// port its readiness probe checks, are the same every time. seen avoids duplicates.
	var portMappings []PortMapping
	seen := make(map[string]bool)
	add := func(mapping PortMapping) {
		// Create unique key for port/protocol combination; the first occurrence wins
		key := fmt.Sprintf("%d-%s", mapping.Port, mapping.Protocol)
		if seen[key] {
			return
		}
		seen[key] = true
		portMappings = append(portMappings, mapping)
	}

	// Extract ports from container specs, then init containers
	for _, containers := range [][]v1.Container{pod.Spec.Containers, pod.Spec.InitContainers} {
		for _, container := range containers {
			for _, port := range container.Ports {
				protocol := string(port.Protocol)
				if protocol == "" {
					protocol = DefaultProtocol
				}
				add(PortMapping{
					Port:     port.ContainerPort,
					Name:     port.Name,
					Protocol: protocol,
				})
			}
		}
	}

	// Extract additional ports from annotation (container specs take precedence)
	if extraPorts, exists := pod.Annotations[annWSTunnelExtraPorts]; exists {
		for _, port := range parseExtraPortsAnnotation(extraPorts) {
			add(port)
		}
	}

	return portMappings
}

// parseExtraPortsAnnotation parses additional ports from comma-separated annotation
func parseExtraPortsAnnotation(annotation string) []PortMapping {
	var portMappings []PortMapping

	// Parse comma-separated format: "8080,9090:metrics:UDP,3000:api"
	ports := strings.Split(annotation, ",")
	for _, portStr := range ports {
		portStr = strings.TrimSpace(portStr)
		if portStr == "" {
			continue
		}

		// Parse format: "port:name:protocol" or "port:name" or "port"
		parts := strings.Split(portStr, ":")
		if len(parts) == 0 {
			continue
		}

		port, err := strconv.ParseInt(parts[0], 10, 32)
		if err != nil {
			continue
		}

		name := ""
		if len(parts) > 1 {
			name = parts[1]
		}

		protocol := DefaultProtocol
		if len(parts) > 2 {
			protocol = strings.ToUpper(parts[2])
		}

		portMappings = append(portMappings, PortMapping{
			Port:     int32(port),
			Name:     name,
			Protocol: protocol,
		})
	}

	return portMappings
}

// hasExtraPortsAnnotation checks if pod has extra ports annotation
func hasExtraPortsAnnotation(pod *v1.Pod) bool {
	if pod.Annotations == nil {
		return false
	}
	extraPorts, exists := pod.Annotations[annWSTunnelExtraPorts]
	return exists && strings.TrimSpace(extraPorts) != ""
}

// parseSocketPorts reads the interlink.eu/shadow-socket-ports annotation, a
// comma-separated list of port numbers.
func parseSocketPorts(value string) ([]int32, error) {
	var ports []int32
	for _, field := range strings.Split(value, ",") {
		field = strings.TrimSpace(field)
		n, err := strconv.ParseUint(field, 10, 32)
		if err != nil {
			return nil, fmt.Errorf("%q is not a port number", field)
		}
		if n < 1 || n > 65535 {
			return nil, fmt.Errorf("port %d is outside 1-65535", n)
		}
		ports = append(ports, int32(n))
	}
	return ports, nil
}

// checkSocketPortsRequest refuses, at creation, a pod whose
// interlink.eu/shadow-socket-ports annotation cannot be honoured. Forwarding such
// a port to 127.0.0.1 instead would reach whoever listens there, which is what
// the socket was meant to rule out.
func (p *Provider) checkSocketPortsRequest(pod *v1.Pod) error {
	value := strings.TrimSpace(pod.Annotations[annShadowSocketPorts])
	if value == "" {
		return nil
	}
	switch {
	case !p.isSSHShadow():
		return fmt.Errorf("pod %s/%s sets %s, which needs Network.ShadowMode %q", pod.Namespace, pod.Name, annShadowSocketPorts, ShadowModeSSH)
	case !p.config.Network.EnableTunnel:
		return fmt.Errorf("pod %s/%s sets %s, but Network.EnableTunnel is false", pod.Namespace, pod.Name, annShadowSocketPorts)
	case p.config.Network.SSH.ForwardTarget != SSHForwardTargetNode:
		return fmt.Errorf("pod %s/%s sets %s, which needs Network.SSH.ForwardTarget %q", pod.Namespace, pod.Name, annShadowSocketPorts, SSHForwardTargetNode)
	case pod.Annotations["interlink.eu/pod-vpn"] != "":
		return fmt.Errorf("pod %s/%s sets %s, but interlink.eu/pod-vpn disables its shadow tunnel", pod.Namespace, pod.Name, annShadowSocketPorts)
	}

	ports, err := parseSocketPorts(value)
	if err != nil {
		return fmt.Errorf("pod %s/%s: invalid %s: %w", pod.Namespace, pod.Name, annShadowSocketPorts, err)
	}
	exposed := map[int32]bool{}
	for _, m := range extractPortMappings(pod) {
		if m.Protocol == DefaultProtocol {
			exposed[m.Port] = true
		}
	}
	for _, port := range ports {
		if !exposed[port] {
			return fmt.Errorf("pod %s/%s: %s lists port %d, which is not an exposed TCP port", pod.Namespace, pod.Name, annShadowSocketPorts, port)
		}
	}
	return nil
}

// firstTCPPort is the port the shadow's readiness probe checks, 0 when it forwards
// no TCP port.
func firstTCPPort(ports []PortMapping) int32 {
	for _, port := range ports {
		if port.Protocol != "UDP" {
			return port.Port
		}
	}
	return 0
}

// shadowPortMappings returns the ports the shadow forwards, with the ones listed
// in interlink.eu/shadow-socket-ports marked as unix sockets.
func shadowPortMappings(pod *v1.Pod) []PortMapping {
	ports := extractPortMappings(pod)
	markSocketPorts(pod, ports)
	return ports
}

// markSocketPorts flags the exposed TCP ports the pod lists in
// interlink.eu/shadow-socket-ports. checkSocketPortsRequest has already refused
// the pod if the annotation is malformed.
func markSocketPorts(pod *v1.Pod, ports []PortMapping) {
	value := strings.TrimSpace(pod.Annotations[annShadowSocketPorts])
	if value == "" {
		return
	}
	listed, err := parseSocketPorts(value)
	if err != nil {
		return
	}
	for i := range ports {
		if ports[i].Protocol == DefaultProtocol && slices.Contains(listed, ports[i].Port) {
			ports[i].Socket = true
		}
	}
}

// hasSocketPorts reports whether any port is served on a unix socket.
func hasSocketPorts(ports []PortMapping) bool {
	return slices.ContainsFunc(ports, func(m PortMapping) bool { return m.Socket })
}

// shouldCreateShadow checks if shadow infrastructure should be created
func (p *Provider) shouldCreateShadow(pod *v1.Pod) bool {
	if !p.config.Network.EnableTunnel || pod.Annotations["interlink.eu/pod-vpn"] != "" {
		return false
	}
	if p.reverseRequested(pod) {
		return true
	}
	if !hasExposedPorts(pod) && !hasExtraPortsAnnotation(pod) {
		return false
	}
	// ssh carries TCP only: a pod exposing nothing else would get a shadow with no
	// container to run (see warnOnUDPPorts)
	return !p.isSSHShadow() || slices.ContainsFunc(extractPortMappings(pod), func(m PortMapping) bool {
		return !strings.EqualFold(m.Protocol, "UDP")
	})
}

// isMeshNetworkingDisabled returns true when the pod has opted out of mesh networking
// via the "interlink.eu/mesh-network: disabled" annotation.
func isMeshNetworkingDisabled(pod *v1.Pod) bool {
	if pod == nil || pod.Annotations == nil {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(pod.Annotations[annMeshNetworkDisabled]), "disabled")
}

// handleShadowCreation creates shadow infrastructure and returns the pod IP
func (p *Provider) handleShadowCreation(ctx context.Context, pod *v1.Pod) (string, error) {
	identity, err := computeShadowResourceIdentity(pod)
	if err != nil {
		return "", err
	}

	// Create shadow infrastructure outside virtual node for port exposure
	shadowPod, templateData, err := p.createShadowPod(ctx, pod)
	if err != nil {
		log.G(ctx).Errorf("Failed to create shadow infrastructure for %s/%s: %v", pod.Namespace, pod.Name, err)
		// Clean up any partially created resources
		p.cleanupShadowResources(ctx, identity)
		return "", fmt.Errorf("failed to create shadow infrastructure for exposed ports: %w", err)
	}

	// Wait for shadow pod to get an IP with timeout
	timeout := 30 * time.Second // Configurable timeout
	if timeoutStr := pod.Annotations["interlink.virtual-kubelet.io/wstunnel-timeout"]; timeoutStr != "" {
		if parsedTimeout, err := time.ParseDuration(timeoutStr); err == nil {
			timeout = parsedTimeout
		}
	}

	// This is the address the virtual pod starts with: if the shadow pod is replaced
	// later, the status loop moves it to the replacement (see refreshShadowPodIP).
	podIP, err := p.waitForShadowPodIP(ctx, shadowPod, timeout, identity)
	if err != nil {
		log.G(ctx).Errorf("Failed to get shadow pod IP for %s/%s: %v", pod.Namespace, pod.Name, err)
		return "", err
	}

	// The SSH shadow dials in to the login node, so the workload has nothing to set
	// up on its side: no wstunnel client to launch, no WireGuard config to apply.
	// A shadow that only runs kept containers has no tunnel at all.
	if !p.isSSHShadow() && !templateData.KeptOnly {
		// Add wstunnel client command annotation to the original pod
		if err := p.addWstunnelClientAnnotation(ctx, pod, templateData); err != nil {
			log.G(ctx).Warningf("Failed to add wstunnel client annotation to pod %s/%s: %v", pod.Namespace, pod.Name, err)
			// Note: We don't clean up here since the shadow infrastructure is working,
			// just the annotation failed (non-critical)
		}
	} else if templateData.Reverse != nil {
		// The reverse tunnel is the one ssh case where the workload has something to
		// do: name the forwarded endpoints and wait for the tunnel before starting.
		if err := p.addReversePreExec(ctx, pod, templateData.Reverse); err != nil {
			log.G(ctx).Warningf("Failed to record the reverse tunnel pre-exec on pod %s/%s: %v", pod.Namespace, pod.Name, err)
		}
	}

	return podIP, nil
}

// waitForShadowPodIP waits for shadow pod to get an IP
func (p *Provider) waitForShadowPodIP(ctx context.Context, shadowPod *v1.Pod, timeout time.Duration, identity shadowResourceIdentity) (string, error) {
	log.G(ctx).Infof("Waiting up to %v for shadow pod %s/%s to get an IP", timeout, shadowPod.Namespace, shadowPod.Name)

	start := time.Now()
	for time.Since(start) < timeout {
		updatedDummyPod, err := p.clientSet.CoreV1().Pods(shadowPod.Namespace).Get(ctx, shadowPod.Name, metav1.GetOptions{})
		if err != nil {
			log.G(ctx).Warningf("Failed to get shadow pod status: %v", err)
			time.Sleep(1 * time.Second)
			continue
		}

		if updatedDummyPod.Status.PodIP != "" {
			podIP := updatedDummyPod.Status.PodIP
			log.G(ctx).Infof("Using shadow pod IP %s for virtual pod %s/%s", podIP, identity.Namespace, shadowPod.Name)
			return podIP, nil
		}

		time.Sleep(1 * time.Second)
	}

	// Clean up the shadow infrastructure since it didn't get an IP
	p.cleanupShadowResources(ctx, identity)
	return "", fmt.Errorf("shadow pod %s/%s failed to get an IP within %v timeout", shadowPod.Namespace, shadowPod.Name, timeout)
}

// buildTerminatedContainerStatuses builds a slice of ContainerStatus entries where
// every container is marked as terminated with exit code 1 and the given message.
func buildTerminatedContainerStatuses(containers []v1.Container, message string) []v1.ContainerStatus {
	statuses := make([]v1.ContainerStatus, 0, len(containers))
	for _, container := range containers {
		statuses = append(statuses, v1.ContainerStatus{
			Name:  container.Name,
			Image: container.Image,
			Ready: false,
			State: v1.ContainerState{
				Terminated: &v1.ContainerStateTerminated{
					ExitCode: 1,
					Reason:   "ProviderFailed",
					Message:  message,
				},
			},
		})
	}
	return statuses
}

// handleRemoteExecutionFailure sets the pod to Failed and updates its status when
// RemoteExecution returns an error that is not a benign early-deletion signal.
func (p *Provider) handleRemoteExecutionFailure(ctx context.Context, pod *v1.Pod, podIP string, execErr error) {
	creationError := execErr.Error()

	status, err := PodPhase(p, "Failed", podIP)
	if err != nil {
		log.G(ctx).Error(err)
		return
	}

	pod.Status = status
	pod.Status.Reason = "ProviderFailed"
	pod.Status.Message = creationError
	pod.Status.InitContainerStatuses = buildTerminatedContainerStatuses(pod.Spec.InitContainers, creationError)
	pod.Status.ContainerStatuses = buildTerminatedContainerStatuses(pod.Spec.Containers, creationError)

	if err := p.UpdatePod(ctx, pod); err != nil {
		log.G(ctx).Error(err)
	}
}

// setupVPNPodIP handles IP assignment for pods annotated with interlink.eu/pod-vpn.
// It returns the assigned IP.  When earlyReturn is true the caller should return nil
// immediately (mirroring the original behaviour when listing pods fails).
func (p *Provider) setupVPNPodIP(ctx context.Context, pod *v1.Pod) (ip string, earlyReturn bool, err error) {
	ipSnapshot := p.podIPs.begin()
	podsVPN, listErr := p.clientSet.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
	if listErr != nil {
		log.G(ctx).Warning("Get all pods attached to the VPN")
		return "", true, nil
	}

	log.G(ctx).Debug("Pod lists with pod-vpn enabled has len ", len(podsVPN.Items))

	p.podIPs.refresh(ipSnapshot, podIPsInUse(podsVPN.Items))

	// The address given to a VPN pod is only kept in the annotation of the pod this
	// node tracks, it isn't written back to the API server, so the pods of this node
	// are checked too or a later pod could get an address that's already in use.
	var trackedIPs []string
	p.podsMu.RLock()
	for _, tracked := range p.pods {
		if vpnIP, ok := tracked.Annotations["interlink.eu/pod-ip"]; ok {
			trackedIPs = append(trackedIPs, vpnIP)
		}
	}
	p.podsMu.RUnlock()

	podCIDR := p.node.Spec.PodCIDR
	if podCIDR == "" {
		return "", false, fmt.Errorf("node podCIDR not found")
	}

	_, subnet, parseErr := net.ParseCIDR(podCIDR)
	if parseErr != nil {
		return "", false, parseErr
	}

	var ipList []string
	for cidrIP := subnet.IP.Mask(subnet.Mask); subnet.Contains(cidrIP); incrementIP(cidrIP) {
		ipList = append(ipList, cidrIP.String())
	}
	ipList = ipList[2 : len(ipList)-1]

	minIP := p.config.PodCIDR.MinIP
	maxIP := p.config.PodCIDR.MaxIP

	if minIP < 2 {
		log.G(ctx).Warn("MinIP is less than 2, setting it to 2")
		minIP = 2
	}

	if maxIP > 250 {
		log.G(ctx).Warn("MaxIP is greater than 250, setting it to 250")
		maxIP = 250
	}

	freeIP := p.podIPs.allocate(string(pod.UID), func(used []string) string {
		return findFirstFreeIP(ipList, append(used, trackedIPs...), minIP, maxIP)
	})
	if freeIP == "" {
		return "", false, fmt.Errorf("no free IP found")
	}

	log.G(ctx).Info("First free IP: ", freeIP)
	pod.Annotations["interlink.eu/pod-ip"] = freeIP
	return freeIP, false, nil
}

// setPodInitialStatus sets the pod to Pending and marks PodInitialized=False when
// the pod has init containers.
func (p *Provider) setPodInitialStatus(ctx context.Context, pod *v1.Pod, podIP string) error {
	status, err := PodPhase(p, "Pending", podIP)
	if err != nil {
		log.G(ctx).Error(err)
		return err
	}

	if len(pod.Spec.InitContainers) > 0 {
		for i := range status.Conditions {
			if status.Conditions[i].Type == v1.PodInitialized {
				status.Conditions[i].Status = v1.ConditionFalse
				break
			}
		}
	}

	pod.Status = status
	if updateErr := p.UpdatePod(ctx, pod); updateErr != nil {
		log.G(ctx).Error(updateErr)
	}
	return nil
}

// CreatePod accepts a Pod definition and stores it in memory in p.pods
func (p *Provider) CreatePod(ctx context.Context, pod *v1.Pod) error {
	TracerUpdate(&ctx, "CreatePodVK", pod)

	if err := p.checkSocketPortsRequest(pod); err != nil {
		return err
	}
	if err := p.checkReverseRequest(pod); err != nil {
		return err
	}

	var state v1.ContainerState

	key := pod.UID

	state = v1.ContainerState{
		Waiting: &v1.ContainerStateWaiting{
			Reason:  "Remote pod submitted",
			Message: "The pod has been submitted to the remote plugin for creation",
		},
	}

	podIP := "127.0.0.1"

	// Handle shadow creation if needed
	if p.hasShadow(pod) {
		shadowIP, err := p.handleShadowCreation(ctx, pod)
		if err != nil {
			return err
		}
		// Only a tunnel shadow stands in for the pod on the network.
		if p.hasTunnelShadow(pod) {
			podIP = shadowIP
		}

		if p.config.Network.FullMesh && !isMeshNetworkingDisabled(pod) {
			if pod.Annotations == nil {
				pod.Annotations = make(map[string]string)
			}
			pod.Annotations["interlink.eu/pod-subnet"] = p.node.Spec.PodCIDR
			log.G(ctx).Infof("Added pod subnet annotation %s to pod %s/%s", p.node.Spec.PodCIDR, pod.Namespace, pod.Name)
		}
	}

	if _, ok := pod.Annotations["interlink.eu/pod-vpn"]; ok {
		assignedIP, earlyReturn, vpnErr := p.setupVPNPodIP(ctx, pod)
		if earlyReturn {
			return nil
		}
		if vpnErr != nil {
			return vpnErr
		}
		podIP = assignedIP
	} else if ip, ok := pod.Annotations["interlink.eu/pod-ip"]; ok {
		podIP = ip
	}

	if err := p.setPodInitialStatus(ctx, pod, podIP); err != nil {
		p.podIPs.retire(string(pod.UID))
		return err
	}

	// set pod containers status to notReady and waiting since they haven't started yet
	for _, container := range pod.Spec.Containers {
		pod.Status.ContainerStatuses = append(pod.Status.ContainerStatuses, v1.ContainerStatus{
			Name:         container.Name,
			Image:        container.Image,
			Ready:        false,
			RestartCount: 0,
			State:        state,
		})
	}

	p.podsMu.Lock()
	p.pods[string(key)] = pod
	p.podsMu.Unlock()

	// Create pod asynchronously on the remote plugin
	// we don't care, the statusLoop will eventually reconcile the status
	// The pod is tracked first: the wait for kept init containers mirrors their statuses
	// onto it, and DeletePod can stop that wait.
	waitCtx := p.trackKeptInitWait(ctx, pod)
	go func() {
		if err := p.waitForKeptInitContainers(waitCtx, pod); err != nil {
			log.G(ctx).Warningf("Pod %s/%s not submitted: %v", pod.Namespace, pod.Name, err)
			return
		}
		err := RemoteExecution(ctx, p.config, p, pod, CREATE)
		if err != nil {
			if errors.Is(err, errPodDeletedBeforeCreation) {
				log.G(ctx).Warningf("Pod %s/%s not submitted: %v", pod.Namespace, pod.Name, err)
			} else {
				log.G(ctx).Error(err)
				p.handleRemoteExecutionFailure(ctx, pod, podIP, err)
			}
		}
	}()

	return nil
}

// UpdatePod accepts a Pod definition and updates its reference.
func (p *Provider) UpdatePod(ctx context.Context, pod *v1.Pod) error {
	TracerUpdate(&ctx, "UpdatePodVK", pod)

	p.notifier(pod)

	return nil
}

// DeletePod deletes the specified pod and drops it out of p.pods
//
// The pod is registered as pending deletion before the remote call is attempted,
// and is only dropped from p.pods once the plugin confirms the deletion. A failed
// attempt is returned to the pod controller so it requeues, and the pod also stays
// on the reconciliation sweep (deleteLoop) which keeps retrying after the
// controller has given up. See issue #540.
func (p *Provider) DeletePod(ctx context.Context, pod *v1.Pod) (err error) {
	TracerUpdate(&ctx, "DeletePodVK", pod)

	log.G(ctx).Infof("receive DeletePod %q", pod.Name)

	key := pod.UID

	p.podsMu.RLock()
	_, exists := p.pods[string(key)]
	p.podsMu.RUnlock()
	if !exists {
		return errdefs.NotFound("pod not found")
	}

	// A pod still waiting for its kept init containers is never submitted now.
	p.stopKeptInitWait(string(key))

	// Clean up shadow resources if tunnel is enabled and they exist and no VPN annotation
	if p.hasShadow(pod) {
		if _, released := p.shadowsReleased.LoadAndDelete(string(pod.UID)); !released {
			identity, identityErr := computeShadowResourceIdentity(pod)
			if identityErr != nil {
				log.G(ctx).Warningf("Failed to compute shadow resource identity for %s/%s: %v", pod.Namespace, pod.Name, identityErr)
			} else {
				p.cleanupShadowResources(ctx, identity)
			}
		}
		p.forgetShadowNodeName(pod)
	}

	p.markDeletePending(pod)

	if err = p.deletePodRemote(ctx, pod); err != nil {
		log.G(ctx).Error(err)
		return err
	}

	return nil
}

// deletePodRemote asks the plugin to delete pod and, once it confirms, drops the
// pod from p.pods and from the pending-deletion set and reports the terminated
// status to Kubernetes. The remote error is returned untouched so callers can
// retry; the pod stays tracked until the deletion is confirmed.
func (p *Provider) deletePodRemote(ctx context.Context, pod *v1.Pod) error {
	key := string(pod.UID)

	if !p.beginDeleteAttempt(key) {
		return fmt.Errorf("remote deletion of pod %s/%s is already in progress", pod.Namespace, pod.Name)
	}

	err := RemoteExecution(ctx, p.config, p, pod, DELETE)
	p.finishDeleteAttempt(key, err)
	if err != nil {
		return err
	}
	p.podIPs.retire(key)

	p.podsMu.Lock()
	delete(p.pods, key)
	p.podsMu.Unlock()
	p.keptLogs.Delete(key)
	p.keptLogRetrySince.Delete(key)

	now := metav1.Now()
	pod.Status.Reason = "VKProviderPodDeleted"

	for idx := range pod.Status.ContainerStatuses {
		pod.Status.ContainerStatuses[idx].Ready = false
		pod.Status.ContainerStatuses[idx].State = v1.ContainerState{
			Terminated: &v1.ContainerStateTerminated{
				Message:    "VK provider terminated container upon deletion",
				FinishedAt: now,
				Reason:     "VKProviderPodContainerDeleted",
			},
		}
	}
	for idx := range pod.Status.InitContainerStatuses {
		pod.Status.InitContainerStatuses[idx].Ready = false
		pod.Status.InitContainerStatuses[idx].State = v1.ContainerState{
			Terminated: &v1.ContainerStateTerminated{
				Message:    "VK provider terminated container upon deletion",
				FinishedAt: now,
				Reason:     "VKProviderPodContainerDeleted",
			},
		}
	}

	// tell k8s it's terminated
	return p.UpdatePod(ctx, pod)
}

// markDeletePending registers pod as awaiting confirmation of its remote deletion.
// Calling it again for a pod already pending keeps the existing attempt count and
// backoff, so repeated DeletePod calls from the pod controller do not reset it.
func (p *Provider) markDeletePending(pod *v1.Pod) {
	p.pendingDeletesMu.Lock()
	defer p.pendingDeletesMu.Unlock()

	if p.pendingDeletes == nil {
		p.pendingDeletes = make(map[string]*pendingDelete)
	}
	if _, ok := p.pendingDeletes[string(pod.UID)]; !ok {
		p.pendingDeletes[string(pod.UID)] = &pendingDelete{pod: pod.DeepCopy()}
	}
}

// beginDeleteAttempt claims the right to issue a remote deletion for key. It
// returns false when another attempt is already in flight, which keeps the
// controller-driven retries and the sweep from issuing duplicate /delete calls.
func (p *Provider) beginDeleteAttempt(key string) bool {
	p.pendingDeletesMu.Lock()
	defer p.pendingDeletesMu.Unlock()

	entry, ok := p.pendingDeletes[key]
	if !ok {
		// Not tracked (e.g. a direct call): nothing to serialise against.
		return true
	}
	if entry.inFlight {
		return false
	}
	entry.inFlight = true
	entry.attempts++
	return true
}

// finishDeleteAttempt records the outcome of an attempt: on success the pod stops
// being tracked, on failure the next attempt is pushed out by an exponential
// backoff capped at deleteRetryMaxBackoff.
func (p *Provider) finishDeleteAttempt(key string, err error) {
	p.pendingDeletesMu.Lock()
	defer p.pendingDeletesMu.Unlock()

	entry, ok := p.pendingDeletes[key]
	if !ok {
		return
	}
	if err == nil {
		delete(p.pendingDeletes, key)
		return
	}

	entry.inFlight = false
	entry.nextTry = time.Now().Add(deleteRetryBackoff(entry.attempts))
}

// deleteRetryBackoff returns the delay before the given attempt number is retried.
func deleteRetryBackoff(attempts int) time.Duration {
	backoff := deleteRetryBaseBackoff
	for i := 1; i < attempts; i++ {
		backoff *= 2
		if backoff >= deleteRetryMaxBackoff {
			return deleteRetryMaxBackoff
		}
	}
	return backoff
}

// deleteLoop periodically retries remote deletions that the plugin has not
// confirmed yet.
//
// The pod controller alone is not enough to guarantee delivery: it abandons a pod
// after queue.MaxRetries, and it stops calling DeletePod entirely once the pod is
// no longer running (it force-deletes it from the API server instead). Either way
// the pod would stay in p.pods forever with its remote job still alive, which is
// the leak described in issue #540. This sweep keeps retrying until /delete
// succeeds.
func (p *Provider) deleteLoop(ctx context.Context) {
	ticker := time.NewTicker(deleteSweepInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}

		p.reconcilePendingDeletes(ctx, time.Now())
	}
}

// reconcilePendingDeletes retries every pending deletion whose backoff has elapsed
// at the given time.
func (p *Provider) reconcilePendingDeletes(ctx context.Context, now time.Time) {
	for _, pod := range p.pendingDeletesDue(now) {
		log.G(ctx).Infof("retrying unconfirmed remote deletion of pod %s/%s", pod.Namespace, pod.Name)

		if err := p.deletePodRemote(ctx, pod); err != nil {
			log.G(ctx).Errorf("remote deletion of pod %s/%s still failing, will retry: %v", pod.Namespace, pod.Name, err)
			continue
		}

		log.G(ctx).Infof("remote deletion of pod %s/%s confirmed by the plugin", pod.Namespace, pod.Name)
	}
}

// pendingDeletesDue returns the pods whose remote deletion should be retried now.
// The canonical pod from p.pods is preferred over the copy taken at DeletePod time
// so that the status reported to Kubernetes on success is the current one.
func (p *Provider) pendingDeletesDue(now time.Time) []*v1.Pod {
	p.pendingDeletesMu.Lock()
	due := make([]string, 0, len(p.pendingDeletes))
	fallbacks := make(map[string]*v1.Pod, len(p.pendingDeletes))
	for key, entry := range p.pendingDeletes {
		if entry.inFlight || now.Before(entry.nextTry) {
			continue
		}
		due = append(due, key)
		fallbacks[key] = entry.pod
	}
	p.pendingDeletesMu.Unlock()

	pods := make([]*v1.Pod, 0, len(due))
	p.podsMu.RLock()
	for _, key := range due {
		if canonical, ok := p.pods[key]; ok {
			pods = append(pods, canonical.DeepCopy())
			continue
		}
		pods = append(pods, fallbacks[key].DeepCopy())
	}
	p.podsMu.RUnlock()

	return pods
}

func (p *Provider) GetPod(_ context.Context, _ string, _ string) (*v1.Pod, error) {
	return &v1.Pod{}, fmt.Errorf("NOT IMPLEMENTED")
}

func (p *Provider) GetPodStatus(_ context.Context, _ string, _ string) (*v1.PodStatus, error) {
	return &v1.PodStatus{}, fmt.Errorf("NOT IMPLEMENTED")
}

// GetPodByUID returns a pod by name that is stored in memory.
func (p *Provider) GetPodByUID(ctx context.Context, namespace, name string, uid k8stypes.UID) (pod *v1.Pod, err error) {
	start := time.Now().Unix()
	tracer := otel.Tracer("interlink-service")
	ctx, span := tracer.Start(ctx, "GetPodVK", trace.WithAttributes(
		attribute.String("pod.name", name),
		attribute.String("pod.namespace", namespace),
		attribute.Int64("start.timestamp", start),
	))
	defer span.End()
	defer types.SetDurationSpan(start, span)

	log.G(ctx).Infof("receive GetPod %q", name)

	p.podsMu.RLock()
	pod, ok := p.pods[string(uid)]
	p.podsMu.RUnlock()
	if ok {
		return pod, nil
	}

	return nil, errdefs.NotFoundf("pod \"%s/%s\" is not known to the provider", namespace, name)
}

// GetPodStatusByUID returns the status of a pod by name that is "running".
// returns nil if a pod by that name is not found.
func (p *Provider) GetPodStatusByUID(ctx context.Context, namespace, name string, uid k8stypes.UID) (*v1.PodStatus, error) {
	podTmp := v1.Pod{
		TypeMeta: metav1.TypeMeta{},
		ObjectMeta: metav1.ObjectMeta{
			Name:      name,
			Namespace: namespace,
		},
	}
	TracerUpdate(&ctx, "GetPodStatusVK", &podTmp)

	pod, err := p.GetPodByUID(ctx, namespace, name, uid)
	if err != nil {
		return nil, err
	}

	return &pod.Status, nil
}

// GetPods returns a list of all pods known to be "running".
func (p *Provider) GetPods(ctx context.Context) ([]*v1.Pod, error) {
	TracerUpdate(&ctx, "GetPodsVK", nil)

	err := p.initClientSet(ctx)
	if err != nil {
		return nil, err
	}

	err = p.RetrievePodsFromCluster(ctx)
	if err != nil {
		return nil, err
	}

	var pods []*v1.Pod

	p.podsMu.RLock()
	for _, pod := range p.pods {
		pods = append(pods, pod)
	}
	p.podsMu.RUnlock()

	go p.statusLoop(ctx)
	p.deleteLoopOnce.Do(func() {
		go p.deleteLoop(ctx)
	})

	return pods, nil
}

// NotifyPods is called to set a pod notifier callback function. Also starts the go routine to monitor all vk pods
func (p *Provider) NotifyPods(_ context.Context, f func(*v1.Pod)) {
	p.notifier = f
}

// statusLoopInterval is how often statusLoop polls the plugin for the pods' status.
var statusLoopInterval = 5 * time.Second

// SetEventRecorder sets where the provider records Events on pods, normally the
// recorder the pod controller uses.
func (p *Provider) SetEventRecorder(r record.EventRecorder) {
	p.eventRecorder = r
}

// statusLoop preiodically monitoring the status of all the pods in p.pods
func (p *Provider) statusLoop(ctx context.Context) {
	t := time.NewTimer(statusLoopInterval)
	if !t.Stop() {
		<-t.C
	}

	for {
		log.G(ctx).Info("statusLoop")
		t.Reset(statusLoopInterval)
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}

		// Rebuild the set of used IPs from the cluster. On a listing error keep the
		// previous set, otherwise addresses in use would be reported as free.
		ipSnapshot := p.podIPs.begin()
		clusterPods, err := p.clientSet.CoreV1().Pods("").List(ctx, metav1.ListOptions{})
		if err != nil {
			log.G(ctx).Error(err)
		} else {
			p.podIPs.refresh(ipSnapshot, podIPsInUse(clusterPods.Items))
		}

		log.G(ctx).Debug("Pod lists with pod-vpn enabled has len ", len(clusterPods.Items))

		// The same list holds the shadow pods, so following a replaced one costs no
		// extra API call. A failed list comes back empty, which moves no address.
		shadowPods := indexShadowPods(clusterPods.Items)

		token := ""
		if p.config.VKTokenFile != "" {
			b, err := os.ReadFile(p.config.VKTokenFile) // just pass the file name
			if err != nil {
				fmt.Print(err)
			}
			token = string(b)
		}

		// Take a snapshot of the pods map under a read lock so that concurrent
		// CreatePod/DeletePod calls do not race with the iteration.
		// Deep-copy each pod so that reads of pod fields below do not race with
		// concurrent status mutations in CreatePod's goroutine or checkPodsStatus.
		p.podsMu.RLock()
		podsCopy := make([]*v1.Pod, 0, len(p.pods))
		for _, pod := range p.pods {
			podsCopy = append(podsCopy, pod.DeepCopy())
		}
		p.podsMu.RUnlock()

		for _, pod := range podsCopy {
			if pod.Status.Phase != "Initializing" {
				// Skip re-querying remote for pods already in a terminal state.
				if pod.Status.Phase == v1.PodFailed || pod.Status.Phase == v1.PodSucceeded {
					p.releaseShadowOfEndedPod(ctx, pod)
					continue
				}
				_, err := checkPodsStatus(ctx, p, pod, token, p.config)
				if err != nil {
					log.G(ctx).Error(err)
				}
				p.refreshShadowPodIP(ctx, pod, shadowPods)
				// Use a fresh snapshot of the canonical pod (updated by checkPodsStatus
				// and refreshShadowPodIP under podsMu.Lock) rather than the pre-snapshot
				// deep copy, so the notifier sees the latest status.
				p.podsMu.RLock()
				canonical, exists := p.pods[string(pod.UID)]
				var notifyPod *v1.Pod
				if exists {
					notifyPod = canonical.DeepCopy()
				}
				p.podsMu.RUnlock()
				if notifyPod != nil {
					p.releaseShadowOfEndedPod(ctx, notifyPod)
					p.asyncUpdate(ctx, notifyPod)
				}
			}
		}

		log.G(ctx).Info("statusLoop=end")
	}
}

func (p *Provider) asyncUpdate(ctx context.Context, pod *v1.Pod) {
	err := p.UpdatePod(ctx, pod)
	if err != nil {
		log.G(ctx).Error(err)
	}
}

func AddSessionContext(req *http.Request, sessionContext string) {
	req.Header.Set("InterLink-Http-Session", sessionContext)
}

func GetSessionContextMessage(sessionContext string) string {
	return "HTTP InterLink session " + sessionContext + ": "
}

// GetLogs implements the logic for interLink pod logs retrieval.
func (p *Provider) GetLogs(ctx context.Context, namespace, podName, containerName string, opts api.ContainerLogOpts) (io.ReadCloser, error) {
	start := time.Now().Unix()
	tracer := otel.Tracer("interlink-service")
	ctx, span := tracer.Start(ctx, "GetLogsVK", trace.WithAttributes(
		attribute.Int64("start.timestamp", start),
	))
	defer span.End()
	defer types.SetDurationSpan(start, span)

	// For debugging purpose, when we have many API calls, we can differentiate each one.
	sessionNumber := mathrand.Intn(100000)
	sessionContext := "GetLogs#" + strconv.Itoa(sessionNumber)
	sessionContextMessage := GetSessionContextMessage(sessionContext)

	log.G(ctx).Infof(sessionContextMessage+"receive GetPodLogs %q", podName)

	pod, err := p.clientSet.CoreV1().Pods(namespace).Get(ctx, podName, metav1.GetOptions{})
	if err != nil {
		return nil, err
	}
	if isKeptContainer(pod, containerName) {
		return p.keptContainerLogs(ctx, pod, containerName, opts)
	}

	logsRequest := types.LogStruct{
		Namespace:     namespace,
		PodUID:        string(pod.UID),
		PodName:       podName,
		ContainerName: containerName,
		Opts:          types.ContainerLogOpts(opts),
	}

	return LogRetrieval(ctx, p.config, logsRequest, p.clientHTTPTransport, sessionContext)
}

// GetStatsSummary returns dummy stats for all pods known by this provider.
func (p *Provider) GetStatsSummary(ctx context.Context) (*stats.Summary, error) {
	start := time.Now().Unix()
	tracer := otel.Tracer("interlink-service")
	_, span := tracer.Start(ctx, "GetStatsSummaryVK", trace.WithAttributes(
		attribute.Int64("start.timestamp", start),
	))
	defer span.End()
	defer types.SetDurationSpan(start, span)

	// Grab the current timestamp so we can report it as the time the stats were generated.
	time := metav1.NewTime(time.Now())

	// Create the Summary object that will later be populated with node and pod stats.
	res := &stats.Summary{}

	// Populate the Summary object with basic node stats.
	res.Node = stats.NodeStats{
		NodeName:  p.nodeName,
		StartTime: metav1.NewTime(p.startTime),
	}

	// Populate the Summary object with dummy stats for each pod known by this provider.
	p.podsMu.RLock()
	podsCopy := make([]*v1.Pod, 0, len(p.pods))
	for _, pod := range p.pods {
		podsCopy = append(podsCopy, pod.DeepCopy())
	}
	p.podsMu.RUnlock()

	for _, pod := range podsCopy {
		var (
			// totalUsageNanoCores will be populated with the sum of the values of UsageNanoCores computes across all containers in the pod.
			totalUsageNanoCores uint64
			// totalUsageBytes will be populated with the sum of the values of UsageBytes computed across all containers in the pod.
			totalUsageBytes uint64
		)

		// Create a PodStats object to populate with pod stats.
		pss := stats.PodStats{
			PodRef: stats.PodReference{
				Name:      pod.Name,
				Namespace: pod.Namespace,
				UID:       string(pod.UID),
			},
			StartTime: pod.CreationTimestamp,
		}

		// Iterate over all containers in the current pod to compute dummy stats.
		for _, container := range pod.Spec.Containers {
			// Grab a dummy value to be used as the total CPU usage.
			// The value should fit a uint32 in order to avoid overflows later on when computing pod stats.
			dummyUsageNanoCores := uint64(9999)
			totalUsageNanoCores += dummyUsageNanoCores
			// Create a dummy value to be used as the total RAM usage.
			// The value should fit a uint32 in order to avoid overflows later on when computing pod stats.
			dummyUsageBytes := uint64(9999)
			totalUsageBytes += dummyUsageBytes
			// Append a ContainerStats object containing the dummy stats to the PodStats object.
			pss.Containers = append(pss.Containers, stats.ContainerStats{
				Name:      container.Name,
				StartTime: pod.CreationTimestamp,
				CPU: &stats.CPUStats{
					Time:           time,
					UsageNanoCores: &dummyUsageNanoCores,
				},
				Memory: &stats.MemoryStats{
					Time:       time,
					UsageBytes: &dummyUsageBytes,
				},
			})
		}

		// Populate the CPU and RAM stats for the pod and append the PodsStats object to the Summary object to be returned.
		pss.CPU = &stats.CPUStats{
			Time:           time,
			UsageNanoCores: &totalUsageNanoCores,
		}
		pss.Memory = &stats.MemoryStats{
			Time:       time,
			UsageBytes: &totalUsageBytes,
		}
		res.Pods = append(res.Pods, pss)
	}

	// Return the dummy stats.
	return res, nil
}

// RetrievePodsFromCluster scans all pods registered to the K8S cluster and re-assigns the ones with a valid JobID to the Virtual Kubelet.
// This will run at the initiation time only
func (p *Provider) RetrievePodsFromCluster(ctx context.Context) error {
	start := time.Now().Unix()
	tracer := otel.Tracer("interlink-service")
	ctx, span := tracer.Start(ctx, "RetrievePodsFromCluster", trace.WithAttributes(
		attribute.Int64("start.timestamp", start),
	))
	defer span.End()
	defer types.SetDurationSpan(start, span)

	log.G(ctx).Info("Retrieving ALL Pods registered to the cluster and owned by VK")

	// One list across all namespaces, filtered by the API server to the pods
	// bound to this node, the same way the kubelet lists its own pods. Walking
	// every namespace cost one call per namespace and pulled every pod of the
	// cluster, and a failed call was only returned when it was the last one.
	podsList, err := p.clientSet.CoreV1().Pods(metav1.NamespaceAll).List(ctx, metav1.ListOptions{
		FieldSelector: fields.OneTermEqualSelector("spec.nodeName", p.nodeName).String(),
	})
	if err != nil {
		log.G(ctx).Errorf("Unable to retrieve the pods bound to node %s: %v", p.nodeName, err)
		return err
	}

	for i := range podsList.Items {
		pod := &podsList.Items[i]
		if CheckIfAnnotationExists(pod, "JobID") && p.nodeName == pod.Spec.NodeName {
			p.podsMu.Lock()
			p.pods[string(pod.UID)] = pod
			p.podsMu.Unlock()
			p.notifier(pod)
		}
	}

	return nil
}

// CheckIfAnnotationExists checks if a specific annotation (key) is available between the annotation of a pod
func CheckIfAnnotationExists(pod *v1.Pod, key string) bool {
	_, ok := pod.Annotations[key]

	return ok
}

func (p *Provider) initClientSet(ctx context.Context) error {
	start := time.Now().Unix()
	tracer := otel.Tracer("interlink-service")
	ctx, span := tracer.Start(ctx, "InitClientSet", trace.WithAttributes(
		attribute.Int64("start.timestamp", start),
	))
	defer span.End()
	defer types.SetDurationSpan(start, span)

	if p.clientSet == nil || p.gwClientSet == nil {
		kubeconfig := os.Getenv("KUBECONFIG")

		config, err := clientcmd.BuildConfigFromFlags("", kubeconfig)
		if err != nil {
			log.G(ctx).Error(err)
			return err
		}

		if p.clientSet == nil {
			p.clientSet, err = kubernetes.NewForConfig(config)
			if err != nil {
				log.G(ctx).Error(err)
				return err
			}
		}

		if p.gwClientSet == nil {
			p.gwClientSet, err = gwclient.NewForConfig(config)
			if err != nil {
				log.G(ctx).Error(err)
				return err
			}
		}
	}

	return nil
}
