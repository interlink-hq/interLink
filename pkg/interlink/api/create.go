package api

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"text/template"
	"time"

	"github.com/containerd/containerd/log"

	types "github.com/interlink-hq/interlink/pkg/interlink"
)

// CreateHandler handles HTTP POST requests to create pods on remote systems.
// This endpoint receives pod creation requests from the Virtual Kubelet, processes them
// by gathering all necessary resources (ConfigMaps, Secrets, projected volumes), and
// forwards the complete pod specification to the configured sidecar plugin.
//
// The handler supports optional job script generation through either:
//   - JobScriptBuilderURL: An external service that generates job scripts
//   - JobScriptTemplate: A local template file for job script generation
//
// Request body: JSON-encoded PodCreateRequests
// Response: JSON-encoded CreateStruct array with pod UID to job ID mappings
//
// HTTP Status Codes:
//   - 200: Pod creation request processed successfully
//   - 500: Internal server error (configuration issues, sidecar communication failures)
//   - Other codes: relayed from the sidecar plugin, or from the JobScriptBuilderURL when
//     building the job script fails
func (h *InterLinkHandler) CreateHandler(w http.ResponseWriter, r *http.Request) {
	start := time.Now().UnixMicro()
	ctx, span, sessionContext := h.startAPITrace(r, "CreateAPI", "/create", start)
	defer span.End()
	defer types.SetDurationSpan(start, span)
	// X-Forwarded-Email and X-Forwarded-User identify a person, so they follow
	// the same opt-in rule as the other client details.
	if h.Config.Tracing.Detailed {
		defer types.SetInfoFromHeaders(span, &r.Header)
	}

	log.G(h.Ctx).Info("InterLink: received Create call")

	var statusCode int

	bodyBytes, err := io.ReadAll(r.Body)
	if err != nil {
		statusCode = http.StatusInternalServerError
		w.WriteHeader(statusCode)
		log.G(h.Ctx).Error(err)
		types.SetSpanError(span, statusCode, err)
		return
	}
	setRequestBodySize(span, bodyBytes)

	var req *http.Request           // request to forward to sidecar
	var pod types.PodCreateRequests // request for interlink
	err = json.Unmarshal(bodyBytes, &pod)
	if err != nil {
		statusCode = http.StatusInternalServerError
		log.G(h.Ctx).Error(err)
		w.WriteHeader(statusCode)
		types.SetSpanError(span, statusCode, err)
		return
	}

	setCreateRequestSpanAttributes(span, pod, h.Config.Tracing.Detailed)

	data, err := getData(ctx, h.Config, pod, span)
	if err != nil {
		statusCode = http.StatusInternalServerError
		log.G(h.Ctx).Error(err)
		w.WriteHeader(statusCode)
		types.SetSpanError(span, statusCode, err)
		return
	}

	if log.G(h.Ctx).Logger.IsLevelEnabled(log.DebugLevel) {
		// For debugging purpose only.
		allContainers := pod.Pod.Spec.InitContainers
		allContainers = append(allContainers, pod.Pod.Spec.Containers...)
		for _, container := range allContainers {
			for _, envVar := range container.Env {
				log.G(h.Ctx).Debug("InterLink VK environment variable to pod ", pod.Pod.Name, " container: ", container.Name, " env: ", envVar.Name, " value: ", envVar.Value)
			}
		}
	}

	// Here we fill the job.sh template is passed.
	switch {
	case pod.JobScriptBuilderURL != "":
		log.G(h.Ctx).Info("JobScriptBuilderURL: ", pod.JobScriptBuilderURL)
		if h.Config.JobScriptBuildConfig == nil {
			statusCode = http.StatusInternalServerError
			errNoBuildConfig := fmt.Errorf("JobScript URL requested, but interlink does not have any Script build config set")
			log.L.Error(errNoBuildConfig)
			w.WriteHeader(statusCode)
			types.SetSpanError(span, statusCode, errNoBuildConfig)
			return
		}
		log.G(h.Ctx).Info("InterLink: asking JobScriptURL for job.sh")

		data.JobScriptBuild = *h.Config.JobScriptBuildConfig

		bodyBytes, err = json.Marshal(data)
		if err != nil {
			statusCode = http.StatusInternalServerError
			log.G(h.Ctx).Errorf("Failed to marshal job data: %v | data: %+v", err, data)
			w.WriteHeader(statusCode)
			types.SetSpanError(span, statusCode, err)
			return
		}
		log.G(h.Ctx).Debugf("Marshalled job data: %s", string(bodyBytes))
		log.G(h.Ctx).Infof("POST payload to JobScriptBuilder: %s", string(bodyBytes))

		reader := bytes.NewReader(bodyBytes)
		req, err = http.NewRequestWithContext(ctx, http.MethodPost, pod.JobScriptBuilderURL, reader)
		if err != nil {
			statusCode = http.StatusInternalServerError
			log.G(h.Ctx).Errorf("Failed to create POST request to JobScriptBuilder: %v | URL: %s", err, pod.JobScriptBuilderURL)
			w.WriteHeader(statusCode)
			types.SetSpanError(span, statusCode, err)
			return
		}

		req.Header.Set("Content-Type", "application/json")

		log.G(h.Ctx).Infof("Sending POST to JobScriptBuilder at %s with session: %+v", pod.JobScriptBuilderURL, sessionContext)

		// No ForwardAccessToken here, deliberately: JobScriptBuilderURL comes
		// from the pod spec, so it can point anywhere, including outside the
		// deployment. The caller's token must not leave the trust boundary.
		// ReqWithError writes the builder's status code to its ResponseWriter.
		// The caller must not get it: it is answered once, by the plugin's
		// create below, or with the builder's error if that fails.
		var builderStatus statusRecorder
		bodyBytesResp, err := ReqWithError(ctx, req, &builderStatus, start, span, false, true, sessionContext, http.DefaultClient)
		if err != nil {
			statusCode = builderStatus.code
			if statusCode == 0 || statusCode == http.StatusOK {
				statusCode = http.StatusInternalServerError
			}
			writePodGroupError(h.Ctx, w, span, statusCode, fmt.Errorf("JobScriptBuilder request failed: %w", err))
			return
		}

		log.G(h.Ctx).Debugf("Received response from JobScriptBuilder: %s", string(bodyBytesResp))

		data.JobScript = string(bodyBytesResp)
		log.G(h.Ctx).Infof("Updated JobScript successfully (len=%d)", len(data.JobScript))

	case h.Config.JobScriptTemplate != "":
		data.JobScript, err = renderJobScript(h.Config.JobScriptTemplate, data)
		if err != nil {
			statusCode = http.StatusInternalServerError
			log.G(h.Ctx).Error(err)
			w.WriteHeader(statusCode)
			types.SetSpanError(span, statusCode, err)
			return
		}
	}

	// updated to handle single data
	retrievedData := data

	podIP, ok := retrievedData.Pod.Annotations["interlink.eu/pod-ip"]
	if ok {
		retrievedData.Pod.DeepCopy().Status.PodIP = podIP
	}
	bodyBytes, err = json.Marshal(retrievedData)
	if err != nil {
		statusCode = http.StatusInternalServerError
		w.WriteHeader(statusCode)
		log.G(h.Ctx).Error(err)
		types.SetSpanError(span, statusCode, err)
		return
	}
	log.G(h.Ctx).Debug(string(bodyBytes))
	reader := bytes.NewReader(bodyBytes)

	log.G(h.Ctx).Info(req)
	req, err = http.NewRequestWithContext(ctx, http.MethodPost, h.SidecarEndpoint+"/create", reader)
	if err != nil {
		statusCode = http.StatusInternalServerError
		w.WriteHeader(statusCode)
		log.G(h.Ctx).Error(err)
		types.SetSpanError(span, statusCode, err)
		return
	}

	log.G(h.Ctx).Info("InterLink: forwarding Create call to sidecar")

	ForwardAccessToken(r, req)
	_, err = ReqWithError(ctx, req, w, start, span, true, false, sessionContext, h.ClientHTTP)
	if err != nil {
		// ReqWithError has already marked the span as failed.
		log.L.Error(err)
		return
	}

	// The return code was already recorded by ReqWithError, so only the outcome
	// is set here.
	types.SetSpanOK(span, 0)
}

// renderJobScript fills the job script template at path with the data of one pod.
func renderJobScript(path string, data types.RetrievedPodData) (string, error) {
	tmp, err := template.ParseFiles(path)
	if err != nil {
		return "", err
	}

	var tpl bytes.Buffer
	if err := tmp.Execute(&tpl, data); err != nil {
		return "", err
	}
	return tpl.String(), nil
}
