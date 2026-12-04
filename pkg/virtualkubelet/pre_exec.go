package virtualkubelet

import (
	"strings"

	v1 "k8s.io/api/core/v1"
)

// annPreExec holds the commands the plugin runs before the job.
const annPreExec = "slurm-job.vk.io/pre-exec"

// prependPreExec puts script, the set-up interLink generates for the given part
// (mesh or reverse tunnel), in front of the pod's pre-exec.
//
// The pre-exec is patched back onto the Kubernetes object, so CreatePod can see
// its own output again: after a virtual kubelet restart every pod on the node is
// created again from the cluster's copy. The script is wrapped in markers and a
// block left by an earlier pass is dropped first, so the pod keeps a single copy
// instead of gaining one more on every restart.
func prependPreExec(pod *v1.Pod, part, script string) {
	if pod.Annotations == nil {
		pod.Annotations = make(map[string]string)
	}
	begin := "# interLink " + part + " pre-exec begin\n"
	end := "# interLink " + part + " pre-exec end\n"

	rest := pod.Annotations[annPreExec]
	if i := strings.Index(rest, begin); i >= 0 {
		if j := strings.Index(rest[i:], end); j >= 0 {
			rest = rest[:i] + rest[i+j+len(end):]
		}
	}

	if !strings.HasSuffix(script, "\n") {
		script += "\n"
	}
	pod.Annotations[annPreExec] = begin + script + end + rest
}
