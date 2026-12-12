package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	types "github.com/interlink-hq/interlink/pkg/interlink"
)

// With a JobScriptBuilderURL, /create talks to the builder first and then to the plugin.
// The caller must get the plugin's answer, not the builder's, which used to be written
// (and flushed) before the plugin was even called.
func TestCreateHandler_JobScriptBuilderStatus(t *testing.T) {
	_, cleanup := setupTestTracer()
	defer cleanup()

	tests := []struct {
		name          string
		builderStatus int
		sidecarStatus int
		wantStatus    int
		wantBody      string
		wantSidecar   bool
	}{
		{
			name:          "builder and plugin answer",
			builderStatus: http.StatusOK,
			sidecarStatus: http.StatusOK,
			wantStatus:    http.StatusOK,
			wantBody:      `[{"PodUID":"uid-launcher-0","PodJID":"job-1"}]`,
			wantSidecar:   true,
		},
		{
			name:          "plugin refuses after the builder answered",
			builderStatus: http.StatusOK,
			sidecarStatus: http.StatusInternalServerError,
			wantStatus:    http.StatusInternalServerError,
			wantBody:      "plugin is full",
			wantSidecar:   true,
		},
		{
			name:          "builder unavailable",
			builderStatus: http.StatusServiceUnavailable,
			wantStatus:    http.StatusServiceUnavailable,
			wantBody:      "built for launcher-0",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			builder := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data types.RetrievedPodData
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&data))
				w.WriteHeader(tt.builderStatus)
				if _, err := io.WriteString(w, "built for "+data.Pod.Name); err != nil {
					panic(err)
				}
			}))
			defer builder.Close()

			sidecarScripts := make(chan string, 1)
			sidecar := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var data types.RetrievedPodData
				assert.NoError(t, json.NewDecoder(r.Body).Decode(&data))
				sidecarScripts <- data.JobScript

				w.WriteHeader(tt.sidecarStatus)
				answer := `[{"PodUID":"uid-launcher-0","PodJID":"job-1"}]`
				if tt.sidecarStatus != http.StatusOK {
					answer = "plugin is full"
				}
				if _, err := io.WriteString(w, answer); err != nil {
					panic(err)
				}
			}))
			defer sidecar.Close()

			handler := &InterLinkHandler{
				Ctx:             context.Background(),
				SidecarEndpoint: sidecar.URL,
				ClientHTTP:      sidecar.Client(),
			}
			handler.Config.JobScriptBuildConfig = &types.ScriptBuildConfig{}

			pod := podGroupPod("launcher-0")
			pod.JobScriptBuilderURL = builder.URL
			body, err := json.Marshal(pod)
			require.NoError(t, err)

			w := httptest.NewRecorder()
			handler.CreateHandler(w, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader(body)))

			assert.Equal(t, tt.wantStatus, w.Code)
			assert.Contains(t, w.Body.String(), tt.wantBody)
			if !tt.wantSidecar {
				assert.Empty(t, sidecarScripts, "the plugin must not be called")
				return
			}
			require.Len(t, sidecarScripts, 1)
			assert.Equal(t, "built for launcher-0", <-sidecarScripts)
			// Only the plugin's answer reaches the caller.
			assert.NotContains(t, w.Body.String(), "built for")
		})
	}
}
