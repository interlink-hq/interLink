package api

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/sdk/trace"
	"go.opentelemetry.io/otel/sdk/trace/tracetest"
	v1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	types "github.com/interlink-hq/interlink/pkg/interlink"
)

// newSpanRecorder installs a tracer provider that keeps finished spans in memory,
// so a test can assert on the outcome the API server actually exports.
func newSpanRecorder(t *testing.T) *tracetest.InMemoryExporter {
	t.Helper()

	exporter := tracetest.NewInMemoryExporter()
	tp := trace.NewTracerProvider(trace.WithSyncer(exporter))
	otel.SetTracerProvider(tp)
	t.Cleanup(func() {
		require.NoError(t, tp.Shutdown(context.Background()))
	})

	return exporter
}

func exportedSpan(t *testing.T, exporter *tracetest.InMemoryExporter, name string) tracetest.SpanStub {
	t.Helper()

	var names []string
	for _, s := range exporter.GetSpans() {
		if s.Name == name {
			return s
		}
		names = append(names, s.Name)
	}
	t.Fatalf("no span named %q was exported, got %v", name, names)
	return tracetest.SpanStub{}
}

func spanAttrString(stub tracetest.SpanStub, key string) (string, bool) {
	for _, a := range stub.Attributes {
		if string(a.Key) == key {
			return a.Value.AsString(), true
		}
	}
	return "", false
}

func spanAttrInt(stub tracetest.SpanStub, key string) (int64, bool) {
	for _, a := range stub.Attributes {
		if string(a.Key) == key {
			return a.Value.AsInt64(), true
		}
	}
	return 0, false
}

// newSidecarHandler returns an InterLinkHandler wired to a sidecar test server
// that always answers with the given status code.
func newSidecarHandler(t *testing.T, sidecarStatus int) *InterLinkHandler {
	t.Helper()

	server, _, client := newUnixTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(sidecarStatus)
		if _, err := io.WriteString(w, `[]`); err != nil {
			panic(err)
		}
	}))
	t.Cleanup(server.Close)

	return &InterLinkHandler{
		Ctx:             context.Background(),
		SidecarEndpoint: testUnixEndpoint,
		ClientHTTP:      client,
	}
}

func testPod() *v1.Pod {
	return &v1.Pod{
		ObjectMeta: metav1.ObjectMeta{Name: "span-pod", Namespace: "ns", UID: "span-pod-uid"},
		Status:     v1.PodStatus{Phase: v1.PodRunning},
	}
}

func mustJSON(t *testing.T, v any) *bytes.Reader {
	t.Helper()
	b, err := json.Marshal(v)
	require.NoError(t, err)
	return bytes.NewReader(b)
}

// A failing sidecar must produce spans that a metrics pipeline can tell apart
// from successful ones. Before this was fixed every span was exported Unset.
func TestHandlerSpansAreMarkedErrorWhenSidecarFails(t *testing.T) {
	PodStatuses.Statuses = make(map[string]types.PodStatus)

	cases := []struct {
		spanName string
		call     func(h *InterLinkHandler, w http.ResponseWriter)
	}{
		{
			spanName: "PingAPI",
			call: func(h *InterLinkHandler, w http.ResponseWriter) {
				h.Ping(w, httptest.NewRequest(http.MethodGet, "/pinglink", nil))
			},
		},
		{
			spanName: "DeleteAPI",
			call: func(h *InterLinkHandler, w http.ResponseWriter) {
				h.DeleteHandler(w, httptest.NewRequest(http.MethodPost, "/delete", mustJSON(t, testPod())))
			},
		},
		{
			spanName: "StatusAPI",
			call: func(h *InterLinkHandler, w http.ResponseWriter) {
				h.StatusHandler(w, httptest.NewRequest(http.MethodGet, "/status", mustJSON(t, []*v1.Pod{testPod()})))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.spanName, func(t *testing.T) {
			exporter := newSpanRecorder(t)
			h := newSidecarHandler(t, http.StatusInternalServerError)

			tc.call(h, httptest.NewRecorder())

			span := exportedSpan(t, exporter, tc.spanName)
			assert.Equal(t, codes.Error, span.Status.Code, "a failed call must not export an Unset span")
			assert.NotEmpty(t, span.Status.Description, "the failure reason must be recorded")

			code, ok := spanAttrInt(span, "exit.code")
			assert.True(t, ok, "exit.code must be recorded on failure, not only on success")
			assert.NotZero(t, code)
		})
	}
}

func TestHandlerSpansAreMarkedOkWhenSidecarSucceeds(t *testing.T) {
	PodStatuses.Statuses = make(map[string]types.PodStatus)

	cases := []struct {
		spanName string
		call     func(h *InterLinkHandler, w http.ResponseWriter)
	}{
		{
			spanName: "PingAPI",
			call: func(h *InterLinkHandler, w http.ResponseWriter) {
				h.Ping(w, httptest.NewRequest(http.MethodGet, "/pinglink", nil))
			},
		},
		{
			spanName: "DeleteAPI",
			call: func(h *InterLinkHandler, w http.ResponseWriter) {
				h.DeleteHandler(w, httptest.NewRequest(http.MethodPost, "/delete", mustJSON(t, testPod())))
			},
		},
		{
			spanName: "StatusAPI",
			call: func(h *InterLinkHandler, w http.ResponseWriter) {
				h.StatusHandler(w, httptest.NewRequest(http.MethodGet, "/status", mustJSON(t, []*v1.Pod{testPod()})))
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.spanName, func(t *testing.T) {
			exporter := newSpanRecorder(t)
			h := newSidecarHandler(t, http.StatusOK)

			tc.call(h, httptest.NewRecorder())

			span := exportedSpan(t, exporter, tc.spanName)
			assert.Equal(t, codes.Ok, span.Status.Code)

			code, ok := spanAttrInt(span, "exit.code")
			assert.True(t, ok, "exit.code must be recorded on success")
			assert.Equal(t, int64(http.StatusOK), code)
		})
	}
}

// A StatusAPI call served entirely from cache never reaches the sidecar. It used
// to record no exit.code at all, which made it indistinguishable from a failure.
func TestStatusHandlerRecordsOutcomeWhenServedFromCache(t *testing.T) {
	exporter := newSpanRecorder(t)

	pod := testPod()
	pod.Status.Phase = v1.PodSucceeded

	PodStatuses.Statuses = map[string]types.PodStatus{
		string(pod.UID): {PodUID: string(pod.UID), PodName: pod.Name, PodNamespace: pod.Namespace},
	}

	// No sidecar is configured: reaching it would fail the request outright.
	h := &InterLinkHandler{Ctx: context.Background(), SidecarEndpoint: testUnixEndpoint, ClientHTTP: http.DefaultClient}

	w := httptest.NewRecorder()
	h.StatusHandler(w, httptest.NewRequest(http.MethodGet, "/status", mustJSON(t, []*v1.Pod{pod})))

	require.Equal(t, http.StatusOK, w.Code)

	span := exportedSpan(t, exporter, "StatusAPI")
	assert.Equal(t, codes.Ok, span.Status.Code)

	code, ok := spanAttrInt(span, "exit.code")
	assert.True(t, ok, "a cache-served call must still record its return code")
	assert.Equal(t, int64(http.StatusOK), code)
}

// Errors detected by the handler itself never reach ReqWithError, so they are
// only observable if the handler marks the span.
func TestHandlerSpansAreMarkedErrorOnRequestErrors(t *testing.T) {
	t.Run("CreateAPI rejects an unparseable body", func(t *testing.T) {
		exporter := newSpanRecorder(t)
		h := newSidecarHandler(t, http.StatusOK)

		w := httptest.NewRecorder()
		h.CreateHandler(w, httptest.NewRequest(http.MethodPost, "/create", bytes.NewReader([]byte("not json"))))

		require.Equal(t, http.StatusInternalServerError, w.Code)

		span := exportedSpan(t, exporter, "CreateAPI")
		assert.Equal(t, codes.Error, span.Status.Code)
		code, ok := spanAttrInt(span, "exit.code")
		assert.True(t, ok)
		assert.Equal(t, int64(http.StatusInternalServerError), code)
	})

	t.Run("GetLogsAPI rejects an unparseable body", func(t *testing.T) {
		exporter := newSpanRecorder(t)
		h := newSidecarHandler(t, http.StatusOK)

		w := httptest.NewRecorder()
		h.GetLogsHandler(w, httptest.NewRequest(http.MethodGet, "/getLogs", bytes.NewReader([]byte("not json"))))

		require.Equal(t, http.StatusBadRequest, w.Code)

		span := exportedSpan(t, exporter, "GetLogsAPI")
		assert.Equal(t, codes.Error, span.Status.Code)
		code, ok := spanAttrInt(span, "exit.code")
		assert.True(t, ok)
		assert.Equal(t, int64(http.StatusBadRequest), code)
	})
}

// ReqWithError used to record the return code only after its non-OK early
// return, so failures carried no exit.code at all.
func TestReqWithErrorRecordsOutcomeOnBothPaths(t *testing.T) {
	for _, tc := range []struct {
		name         string
		sidecar      int
		expectStatus codes.Code
		expectErr    bool
	}{
		{"sidecar failure", http.StatusInternalServerError, codes.Error, true},
		{"sidecar success", http.StatusOK, codes.Unset, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			exporter := newSpanRecorder(t)

			server, baseURL, client := newUnixTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.sidecar)
				if _, err := io.WriteString(w, "body"); err != nil {
					panic(err)
				}
			}))
			defer server.Close()

			tracer := otel.Tracer("interlink-API")
			ctx, span := tracer.Start(context.Background(), "ReqWithErrorTest")

			req, err := http.NewRequest(http.MethodGet, baseURL, nil)
			require.NoError(t, err)

			_, err = ReqWithError(ctx, req, httptest.NewRecorder(), 0, span, false, true, "session", client)
			if tc.expectErr {
				require.Error(t, err)
			} else {
				require.NoError(t, err)
			}
			span.End()

			stub := exportedSpan(t, exporter, "ReqWithErrorTest")

			// ReqWithError deliberately never sets Ok: the SDK treats Ok as final
			// and would then ignore an error raised later by the caller.
			assert.Equal(t, tc.expectStatus, stub.Status.Code)

			code, ok := spanAttrInt(stub, "exit.code")
			assert.True(t, ok, "the return code must be recorded on both outcomes")
			assert.Equal(t, int64(tc.sidecar), code)
		})
	}
}

// A JSON null inside the pod array used to panic the handler: net/http recovers
// it, so the only visible trace of the failure was a span exported Unset and
// without a return code.
func TestStatusHandlerRejectsNullPodInTheArray(t *testing.T) {
	exporter := newSpanRecorder(t)
	h := newSidecarHandler(t, http.StatusOK)

	w := httptest.NewRecorder()
	h.StatusHandler(w, httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader([]byte(`[null]`))))

	require.Equal(t, http.StatusBadRequest, w.Code)

	span := exportedSpan(t, exporter, "StatusAPI")
	assert.Equal(t, codes.Error, span.Status.Code)
	code, ok := spanAttrInt(span, "exit.code")
	assert.True(t, ok, "a rejected body must still record its return code")
	assert.Equal(t, int64(http.StatusBadRequest), code)
}

// The VK posts the whole pod as JSON to /updateCache. Copying the body into an
// attribute put tens of kilobytes of client-supplied content on the span, large
// enough for one request to break the OTLP export of a whole batch.
func TestUpdateCacheHandlerKeepsTheRawBodyOffTheSpan(t *testing.T) {
	exporter := newSpanRecorder(t)
	h := newSidecarHandler(t, http.StatusOK)

	pod := testPod()
	pod.Annotations = map[string]string{"padding": strings.Repeat("x", 4096)}

	w := httptest.NewRecorder()
	h.UpdateCacheHandler(w, httptest.NewRequest(http.MethodPost, "/updateCache", mustJSON(t, pod)))

	require.Equal(t, http.StatusOK, w.Code)

	span := exportedSpan(t, exporter, "UpdateCacheAPI")
	assert.Equal(t, codes.Ok, span.Status.Code)

	for _, attr := range span.Attributes {
		value := attr.Value.String()
		assert.NotContains(t, value, "padding", "attribute %s carries the request body", attr.Key)
		assert.Less(t, len(value), 256, "attribute %s is too large to be an identifier", attr.Key)
	}

	uid, ok := spanAttrString(span, "pod.uid")
	assert.True(t, ok, "the pod identity must still be recorded")
	assert.Equal(t, string(pod.UID), uid)
}

// 201 and 204 are legal answers from a plugin. Comparing against 200 exactly
// rejected them: the client got an error body over the status it had already
// been sent, and the span recorded a failure for a call that worked.
func TestSuccessfulNon200PluginStatusIsNotAFailure(t *testing.T) {
	for _, status := range []int{http.StatusOK, http.StatusCreated, http.StatusAccepted, http.StatusNoContent} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			exporter := newSpanRecorder(t)

			// The body is written only when the status allows one: a body after
			// 204 is illegal and makes net/http drop the connection, which would
			// fail this test for a reason that has nothing to do with the status.
			server, _, client := newUnixTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(status)
				if status != http.StatusNoContent {
					writeTestResponse(t, w, `[]`)
				}
			}))
			t.Cleanup(server.Close)
			h := &InterLinkHandler{Ctx: context.Background(), SidecarEndpoint: testUnixEndpoint, ClientHTTP: client}

			w := httptest.NewRecorder()
			h.DeleteHandler(w, httptest.NewRequest(http.MethodDelete, "/delete", mustJSON(t, testPod())))

			assert.Equal(t, status, w.Code, "the client must get the status the plugin returned")
			assert.NotContains(t, w.Body.String(), "returned status")

			span := exportedSpan(t, exporter, "DeleteAPI")
			assert.Equal(t, codes.Ok, span.Status.Code)
			code, ok := spanAttrInt(span, "exit.code")
			require.True(t, ok)
			assert.Equal(t, int64(status), code)
		})
	}
}

// Anything outside 2xx stays a failure.
func TestErrorPluginStatusIsStillAFailure(t *testing.T) {
	exporter := newSpanRecorder(t)
	h := newSidecarHandler(t, http.StatusInternalServerError)

	w := httptest.NewRecorder()
	h.DeleteHandler(w, httptest.NewRequest(http.MethodDelete, "/delete", mustJSON(t, testPod())))

	span := exportedSpan(t, exporter, "DeleteAPI")
	assert.Equal(t, codes.Error, span.Status.Code)
	code, ok := spanAttrInt(span, "exit.code")
	require.True(t, ok)
	assert.Equal(t, int64(http.StatusInternalServerError), code)
}

// A failing plugin's response body is returned to the caller and logged, but
// must stay out of every exported span: it can carry anything the plugin echoed.
func TestErrorPluginBodyStaysOutOfSpans(t *testing.T) {
	const pluginBody = "plugin-body-must-not-reach-traces"
	exporter := newSpanRecorder(t)
	server, _, client := newUnixTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusUnprocessableEntity)
		writeTestResponse(t, w, pluginBody)
	}))
	t.Cleanup(server.Close)
	h := &InterLinkHandler{Ctx: context.Background(), SidecarEndpoint: testUnixEndpoint, ClientHTTP: client}

	h.DeleteHandler(httptest.NewRecorder(), httptest.NewRequest(http.MethodDelete, "/delete", mustJSON(t, testPod())))

	spans := exporter.GetSpans()
	require.NotEmpty(t, spans)
	for _, span := range spans {
		assert.NotContains(t, span.Status.Description, pluginBody, "span %s status", span.Name)
		for _, event := range span.Events {
			for _, attr := range event.Attributes {
				assert.NotContains(t, attr.Value.String(), pluginBody, "span %s event %s", span.Name, event.Name)
			}
		}
	}
}

// The VK posts the pod to forget as JSON, while the cache is keyed by pod UID.
// Handing the whole body to deleteCachedStatus matched no key, so the
// invalidation never happened and the call still answered 200.
func TestUpdateCacheHandlerInvalidatesByPodUID(t *testing.T) {
	newSpanRecorder(t)
	h := newSidecarHandler(t, http.StatusOK)
	pod := testPod()

	PodStatuses.Statuses = map[string]types.PodStatus{
		string(pod.UID): {PodUID: string(pod.UID), PodName: pod.Name, PodNamespace: pod.Namespace},
	}

	w := httptest.NewRecorder()
	h.UpdateCacheHandler(w, httptest.NewRequest(http.MethodPost, "/updateCache", mustJSON(t, pod)))

	require.Equal(t, http.StatusOK, w.Code)
	assert.NotContains(t, PodStatuses.Statuses, string(pod.UID), "the cached status must be gone")
}

func TestUpdateCacheHandlerRejectsABodyThatIsNotAPod(t *testing.T) {
	exporter := newSpanRecorder(t)
	h := newSidecarHandler(t, http.StatusOK)

	w := httptest.NewRecorder()
	h.UpdateCacheHandler(w, httptest.NewRequest(http.MethodPost, "/updateCache", bytes.NewReader([]byte("not a pod"))))

	require.Equal(t, http.StatusBadRequest, w.Code)

	span := exportedSpan(t, exporter, "UpdateCacheAPI")
	assert.Equal(t, codes.Error, span.Status.Code)
	code, ok := spanAttrInt(span, "exit.code")
	require.True(t, ok)
	assert.Equal(t, int64(http.StatusBadRequest), code)
}

// X-Forwarded-Email and X-Forwarded-User identify a person: they must not reach
// a span unless detailed tracing was asked for.
func TestClientHeadersAreNotTracedUnlessDetailed(t *testing.T) {
	request := func() *http.Request {
		r := httptest.NewRequest(http.MethodDelete, "/delete", mustJSON(t, testPod()))
		r.Header.Set("X-Forwarded-Email", "someone@example.org")
		r.Header.Set("X-Forwarded-User", "someone")
		return r
	}

	t.Run("off by default", func(t *testing.T) {
		exporter := newSpanRecorder(t)
		h := newSidecarHandler(t, http.StatusOK)

		h.DeleteHandler(httptest.NewRecorder(), request())

		span := exportedSpan(t, exporter, "DeleteAPI")
		_, ok := spanAttrString(span, "X-Forwarded-Email")
		assert.False(t, ok, "the caller email must not be on the span")
		_, ok = spanAttrString(span, "X-Forwarded-User")
		assert.False(t, ok, "the caller user must not be on the span")
	})

	t.Run("recorded when detailed", func(t *testing.T) {
		exporter := newSpanRecorder(t)
		h := newSidecarHandler(t, http.StatusOK)
		h.Config.Tracing.Detailed = true

		h.DeleteHandler(httptest.NewRecorder(), request())

		span := exportedSpan(t, exporter, "DeleteAPI")
		email, ok := spanAttrString(span, "X-Forwarded-Email")
		require.True(t, ok)
		assert.Equal(t, "someone@example.org", email)
	})
}

// ReqWithError writes the upstream status to the client before the handler has
// finished validating, so a failure found afterwards cannot change what the
// caller received. The span must keep the code the client actually observed.
func TestLateFailureKeepsTheCodeTheClientReceived(t *testing.T) {
	exporter := newSpanRecorder(t)

	// The plugin answers 200 with a body the handler cannot unmarshal.
	server, _, client := newUnixTestServer(t, http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		writeTestResponse(t, w, `not the json a status response is made of`)
	}))
	t.Cleanup(server.Close)
	h := &InterLinkHandler{Ctx: context.Background(), SidecarEndpoint: testUnixEndpoint, ClientHTTP: client}

	PodStatuses.Statuses = map[string]types.PodStatus{}
	w := httptest.NewRecorder()
	h.StatusHandler(w, httptest.NewRequest(http.MethodGet, "/status", mustJSON(t, []*v1.Pod{testPod()})))

	require.Equal(t, http.StatusOK, w.Code, "the client was committed to the plugin's status")

	span := exportedSpan(t, exporter, "StatusAPI")
	assert.Equal(t, codes.Error, span.Status.Code, "the failure must still be visible")
	code, ok := spanAttrInt(span, "exit.code")
	require.True(t, ok)
	assert.Equal(t, int64(http.StatusOK), code,
		"the span must report the code the client received, not the 500 that never reached it")
}

// The container name is a workload identifier: the monitoring guide lists
// container names as detailed-only, so GetLogsAPI must not carry it by default.
func TestLogsContainerNameIsNotTracedUnlessDetailed(t *testing.T) {
	logRequest := func() *http.Request {
		return httptest.NewRequest(http.MethodGet, "/getLogs", mustJSON(t, types.LogStruct{
			Namespace:     testDefaultNamespace,
			PodUID:        testPodUID,
			ContainerName: testLogContainerName,
		}))
	}

	t.Run("off by default", func(t *testing.T) {
		exporter := newSpanRecorder(t)
		h := newSidecarHandler(t, http.StatusOK)

		h.GetLogsHandler(httptest.NewRecorder(), logRequest())

		span := exportedSpan(t, exporter, "GetLogsAPI")
		_, ok := spanAttrString(span, "k8s.container.name")
		assert.False(t, ok, "the container name must not be on the span")
	})

	t.Run("recorded when detailed", func(t *testing.T) {
		exporter := newSpanRecorder(t)
		h := newSidecarHandler(t, http.StatusOK)
		h.Config.Tracing.Detailed = true

		h.GetLogsHandler(httptest.NewRecorder(), logRequest())

		span := exportedSpan(t, exporter, "GetLogsAPI")
		name, ok := spanAttrString(span, "k8s.container.name")
		require.True(t, ok)
		assert.Equal(t, testLogContainerName, name)
	})
}

// A top-level null unmarshals into a nil slice without error, and an empty list
// means "every pod" to this handler, so a body of "null" used to answer 200
// with the whole cache in it.
func TestStatusHandlerRejectsATopLevelNullBody(t *testing.T) {
	exporter := newSpanRecorder(t)
	h := newSidecarHandler(t, http.StatusOK)

	pod := testPod()
	PodStatuses.Statuses = map[string]types.PodStatus{
		string(pod.UID): {PodUID: string(pod.UID), PodName: pod.Name, PodNamespace: pod.Namespace},
	}

	w := httptest.NewRecorder()
	h.StatusHandler(w, httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader([]byte("null"))))

	require.Equal(t, http.StatusBadRequest, w.Code)
	assert.NotContains(t, w.Body.String(), string(pod.UID), "the cache must not be returned")

	span := exportedSpan(t, exporter, "StatusAPI")
	assert.Equal(t, codes.Error, span.Status.Code)
	code, ok := spanAttrInt(span, "exit.code")
	require.True(t, ok)
	assert.Equal(t, int64(http.StatusBadRequest), code)
}

// An explicit empty array still means "every pod", which is what the VK relies
// on: only the null body is a malformed request.
func TestStatusHandlerStillServesAnEmptyArrayFromTheCache(t *testing.T) {
	newSpanRecorder(t)
	h := newSidecarHandler(t, http.StatusOK)

	pod := testPod()
	PodStatuses.Statuses = map[string]types.PodStatus{
		string(pod.UID): {PodUID: string(pod.UID), PodName: pod.Name, PodNamespace: pod.Namespace},
	}

	w := httptest.NewRecorder()
	h.StatusHandler(w, httptest.NewRequest(http.MethodPost, "/status", bytes.NewReader([]byte("[]"))))

	require.Equal(t, http.StatusOK, w.Code)
	assert.Contains(t, w.Body.String(), string(pod.UID))
}
