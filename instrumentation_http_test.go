// (c) Copyright IBM Corp. 2021
// (c) Copyright Instana Inc. 2020

package instana_test

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/instana/go-sensor/acceptor"
	"github.com/instana/go-sensor/autoprofile"

	instana "github.com/instana/go-sensor"
	"github.com/instana/go-sensor/w3ctrace"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func BenchmarkTracingNamedHandlerFunc(b *testing.B) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		Service:     "go-sensor-test",
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "action", "/{action}", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintln(w, "Ok")
	})

	req := httptest.NewRequest(http.MethodGet, "/test?q=term", nil)

	rec := httptest.NewRecorder()

	b.ResetTimer()

	for i := 0; i < b.N; i++ {
		h.ServeHTTP(rec, req)
	}
}

func TestTracingNamedHandlerFunc_Write(t *testing.T) {
	recorder := instana.NewTestRecorder()
	opts := &instana.Options{
		Service: "go-sensor-test",
		Tracer: instana.TracerOptions{
			CollectableHTTPHeaders: []string{"x-custom-header-1", "x-custom-header-2"},
		},
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	}

	c := instana.InitCollector(opts)
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "action", "/{action}", func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("X-Response", "true")
		w.Header().Set("X-Custom-Header-2", "response")
		fmt.Fprintln(w, "Ok")
	})

	req := httptest.NewRequest(http.MethodGet, "/test?q=term", nil)
	req.Header.Set("Authorization", "Basic blah")
	req.Header.Set("X-Custom-Header-1", "request")

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "Ok\n", rec.Body.String())

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)

	span := spans[0]
	assert.Equal(t, 0, span.Ec)
	assert.EqualValues(t, instana.EntrySpanKind, span.Kind)
	assert.False(t, span.Synthetic)
	assert.Empty(t, span.CorrelationType)
	assert.Empty(t, span.CorrelationID)
	assert.False(t, span.ForeignTrace)
	assert.Empty(t, span.Ancestor)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Host:   "example.com",
		Status: http.StatusOK,
		Method: "GET",
		Path:   "/test",
		Params: "q=term",
		Headers: map[string]string{
			"x-custom-header-1": "request",
			"x-custom-header-2": "response",
		},
		PathTemplate: "/{action}",
		RouteID:      "action",
	}, data.Tags)

	// check whether the trace context has been sent back to the client
	assert.Equal(t, instana.FormatID(span.TraceID), rec.Header().Get(instana.FieldT))
	assert.Equal(t, instana.FormatID(span.SpanID), rec.Header().Get(instana.FieldS))

	// w3c trace context
	traceparent := rec.Header().Get(w3ctrace.TraceParentHeader)
	assert.Contains(t, traceparent, instana.FormatLongID(span.TraceIDHi, span.TraceID))
	assert.Contains(t, traceparent, instana.FormatID(span.SpanID))

	tracestate := rec.Header().Get(w3ctrace.TraceStateHeader)
	assert.True(t, strings.HasPrefix(
		tracestate,
		"in="+instana.FormatID(span.TraceID)+";"+instana.FormatID(span.SpanID),
	), tracestate)
}

func TestTracingNamedHandlerFunc_InstanaFieldLPriorityOverTraceParentHeader(t *testing.T) {
	type testCase struct {
		headers                 http.Header
		traceParentHeaderSuffix string
	}

	testCases := map[string]testCase{
		"traceparent is suppressed, x-instana-l is not suppressed": {
			headers: http.Header{
				w3ctrace.TraceParentHeader: []string{"00-00000000000000000000000000000001-0000000000000001-00"},
				instana.FieldL:             []string{"1"},
			},
			traceParentHeaderSuffix: "-01",
		},
		"traceparent is suppressed, x-instana-l is absent (is not suppressed by default)": {
			headers: http.Header{
				w3ctrace.TraceParentHeader: []string{"00-00000000000000000000000000000001-0000000000000001-00"},
			},
			traceParentHeaderSuffix: "-01",
		},
		"traceparent is not suppressed, x-instana-l is absent (tracing enabled by default)": {
			headers: http.Header{
				w3ctrace.TraceParentHeader: []string{"00-00000000000000000000000000000001-0000000000000001-01"},
			},
			traceParentHeaderSuffix: "-01",
		},
		"traceparent is not suppressed, x-instana-l is not suppressed": {
			headers: http.Header{
				w3ctrace.TraceParentHeader: []string{"00-00000000000000000000000000000001-0000000000000001-01"},
				instana.FieldL:             []string{"1"},
			},
			traceParentHeaderSuffix: "-01",
		},
		"traceparent is suppressed, x-instana-l is suppressed": {
			headers: http.Header{
				w3ctrace.TraceParentHeader: []string{"00-00000000000000000000000000000001-0000000000000001-00"},
				instana.FieldL:             []string{"0"},
			},
			traceParentHeaderSuffix: "-00",
		},
		"traceparent is not suppressed, x-instana-l is suppressed": {
			headers: http.Header{
				w3ctrace.TraceParentHeader: []string{"00-00000000000000000000000000000001-0000000000000001-01"},
				instana.FieldL:             []string{"0"},
			},
			traceParentHeaderSuffix: "-00",
		},
	}

	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "action", "/test", func(w http.ResponseWriter, req *http.Request) {})

	for name, testCase := range testCases {
		req := httptest.NewRequest(http.MethodGet, "/test", nil)
		req.Header = testCase.headers

		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusOK, rec.Code)
		assert.True(t, strings.HasSuffix(rec.Header().Get(w3ctrace.TraceParentHeader), testCase.traceParentHeaderSuffix), "case '"+name+"' failed")
	}
}

func TestTracingNamedHandlerFunc_WriteHeaders(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "test", "/test", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test?q=term", nil))

	assert.Equal(t, http.StatusNotFound, rec.Code)

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)

	span := spans[0]
	assert.Equal(t, 0, span.Ec)
	assert.EqualValues(t, instana.EntrySpanKind, span.Kind)
	assert.False(t, span.Synthetic)
	assert.Empty(t, span.CorrelationType)
	assert.Empty(t, span.CorrelationID)
	assert.False(t, span.ForeignTrace)
	assert.Empty(t, span.Ancestor)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Status:  http.StatusNotFound,
		Method:  "GET",
		Host:    "example.com",
		Path:    "/test",
		Params:  "q=term",
		RouteID: "test",
	}, data.Tags)

	// check whether the trace context has been sent back to the client
	assert.Equal(t, instana.FormatID(span.TraceID), rec.Header().Get(instana.FieldT))
	assert.Equal(t, instana.FormatID(span.SpanID), rec.Header().Get(instana.FieldS))

	// w3c trace context
	traceparent := rec.Header().Get(w3ctrace.TraceParentHeader)
	assert.Contains(t, traceparent, instana.FormatLongID(span.TraceIDHi, span.TraceID))
	assert.Contains(t, traceparent, instana.FormatID(span.SpanID))

	tracestate := rec.Header().Get(w3ctrace.TraceStateHeader)
	assert.True(t, strings.HasPrefix(
		tracestate,
		"in="+instana.FormatID(span.TraceID)+";"+instana.FormatID(span.SpanID),
	), tracestate)
}

func TestTracingNamedHandlerFunc_W3CTraceContext(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		Service:     "go-sensor-test",
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "test", "/test", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintln(w, "Ok")
	})

	rec := httptest.NewRecorder()

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set(w3ctrace.TraceParentHeader, "00-00000000000000010000000000000002-0000000000000003-01")
	req.Header.Set(w3ctrace.TraceStateHeader, "in=1234;5678,rojo=00f067aa0ba902b7")

	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)

	span := spans[0]

	assert.EqualValues(t, 0x1, span.TraceIDHi)
	assert.EqualValues(t, 0x2, span.TraceID)
	assert.EqualValues(t, 0x3, span.ParentID)

	assert.Equal(t, 0, span.Ec)
	assert.EqualValues(t, instana.EntrySpanKind, span.Kind)
	assert.False(t, span.Synthetic)
	assert.Empty(t, span.CorrelationType)
	assert.Empty(t, span.CorrelationID)
	assert.True(t, span.ForeignTrace)
	assert.Equal(t, &instana.TraceReference{
		TraceID:  "1234",
		ParentID: "5678",
	}, span.Ancestor)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Host:    "example.com",
		Status:  http.StatusOK,
		Method:  "GET",
		Path:    "/test",
		RouteID: "test",
	}, data.Tags)

	// check whether the trace context has been sent back to the client
	assert.Equal(t, instana.FormatID(span.TraceID), rec.Header().Get(instana.FieldT))
	assert.Equal(t, instana.FormatID(span.SpanID), rec.Header().Get(instana.FieldS))

	// w3c trace context
	traceparent := rec.Header().Get(w3ctrace.TraceParentHeader)
	assert.Contains(t, traceparent, instana.FormatLongID(span.TraceIDHi, span.TraceID))
	assert.Contains(t, traceparent, instana.FormatID(span.SpanID))

	tracestate := rec.Header().Get(w3ctrace.TraceStateHeader)
	assert.True(t, strings.HasPrefix(
		tracestate,
		"in="+instana.FormatID(span.TraceID)+";"+instana.FormatID(span.SpanID),
	), tracestate)
}

func TestTracingHandlerFunc_SecretsFiltering(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		Service:     "go-sensor-test",
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "action", "/{action}", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintln(w, "Ok")
	})

	req := httptest.NewRequest(http.MethodGet, "/test?q=term&sensitive_key=s3cr3t&myPassword=qwerty&SECRET_VALUE=1", nil)

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)
	assert.Equal(t, "Ok\n", rec.Body.String())

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)

	span := spans[0]
	assert.Equal(t, 0, span.Ec)
	assert.EqualValues(t, instana.EntrySpanKind, span.Kind)
	assert.False(t, span.Synthetic)
	assert.Empty(t, span.CorrelationType)
	assert.Empty(t, span.CorrelationID)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Host:         "example.com",
		Status:       http.StatusOK,
		Method:       "GET",
		Path:         "/test",
		Params:       "SECRET_VALUE=%3Credacted%3E&myPassword=%3Credacted%3E&q=term&sensitive_key=%3Credacted%3E",
		PathTemplate: "/{action}",
		RouteID:      "action",
	}, data.Tags)

	// check whether the trace context has been sent back to the client
	assert.Equal(t, instana.FormatID(span.TraceID), rec.Header().Get(instana.FieldT))
	assert.Equal(t, instana.FormatID(span.SpanID), rec.Header().Get(instana.FieldS))
}

func TestTracingHandlerFunc_Error(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "test", "/test", func(w http.ResponseWriter, req *http.Request) {
		http.Error(w, "something went wrong", http.StatusInternalServerError)
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))

	assert.Equal(t, http.StatusInternalServerError, rec.Code)

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 2)

	span, logSpan := spans[0], spans[1]
	assert.Equal(t, 1, span.Ec)
	assert.EqualValues(t, instana.EntrySpanKind, span.Kind)
	assert.False(t, span.Synthetic)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Status:  http.StatusInternalServerError,
		Method:  "GET",
		Host:    "example.com",
		Path:    "/test",
		RouteID: "test",
		Error:   "Internal Server Error",
	}, data.Tags)

	assert.Equal(t, span.TraceID, logSpan.TraceID)
	assert.Equal(t, span.SpanID, logSpan.ParentID)
	assert.Equal(t, "log.go", logSpan.Name)

	// assert that log message has been recorded within the span interval
	assert.GreaterOrEqual(t, logSpan.Timestamp, span.Timestamp)
	assert.LessOrEqual(t, logSpan.Duration, span.Duration)

	require.IsType(t, instana.LogSpanData{}, logSpan.Data)
	logData := logSpan.Data.(instana.LogSpanData)

	assert.Equal(t, instana.LogSpanTags{
		Level:   "ERROR",
		Message: `error: "Internal Server Error"`,
	}, logData.Tags)
}

func TestTracingHandlerFunc_SyntheticCall(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "test-handler", "/", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintln(w, "Ok")
	})

	rec := httptest.NewRecorder()

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set(instana.FieldSynthetic, "1")

	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)
	assert.True(t, spans[0].Synthetic)
}

func TestTracingHandlerFunc_EUMCall(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "test-handler", "/", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintln(w, "Ok")
	})

	rec := httptest.NewRecorder()

	req := httptest.NewRequest(http.MethodGet, "/test", nil)
	req.Header.Set(instana.FieldL, "1,correlationType=web;correlationId=eum correlation id")

	h.ServeHTTP(rec, req)

	assert.Equal(t, http.StatusOK, rec.Code)

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)
	assert.Equal(t, "web", spans[0].CorrelationType)
	assert.Equal(t, "eum correlation id", spans[0].CorrelationID)
}


func TestTracingHandlerFunc_ServerTiming(t *testing.T) {
	tests := map[string]struct {
		disable bool
		// existing is set by an outer middleware, i.e. before the tracing handler runs
		existing []string
		// fromHandler is added by the wrapped handler, i.e. after the Instana headers have been injected
		fromHandler string
		// expected returns the expected Server-Timing values given the trace ID
		expected func(traceID string) []string
	}{
		"enabled by default": {
			expected: func(traceID string) []string {
				return []string{"intid;desc=" + traceID}
			},
		},
		"enabled, existing values are extended": {
			existing: []string{"db;dur=53, app;dur=47.2", `cache;desc="Cache Read";dur=23.2`},
			expected: func(traceID string) []string {
				return []string{`db;dur=53, app;dur=47.2, cache;desc="Cache Read";dur=23.2, intid;desc=` + traceID}
			},
		},
		"disabled": {
			disable:  true,
			expected: func(string) []string { return nil },
		},
		"disabled, existing values are untouched": {
			disable:  true,
			existing: []string{"db;dur=53, app;dur=47.2", `cache;desc="Cache Read";dur=23.2`},
			expected: func(string) []string {
				return []string{"db;dur=53, app;dur=47.2", `cache;desc="Cache Read";dur=23.2`}
			},
		},
		"disabled, value added by the handler is the only one": {
			disable:     true,
			fromHandler: "app;dur=12",
			expected:    func(string) []string { return []string{"app;dur=12"} },
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			recorder := instana.NewTestRecorder()
			c := instana.InitCollector(&instana.Options{
				AgentClient: alwaysReadyClient{},
				Recorder:    recorder,
				Tracer:      instana.TracerOptions{DisableServerTiming: tc.disable},
			})
			defer instana.ShutdownCollector()

			traced := instana.TracingNamedHandlerFunc(c, "test-handler", "/", func(w http.ResponseWriter, req *http.Request) {
				if tc.fromHandler != "" {
					w.Header().Add("Server-Timing", tc.fromHandler)
				}
				fmt.Fprintln(w, "Ok")
			})

			// outer middleware, sets Server-Timing values before the tracing handler is invoked
			h := http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
				for _, v := range tc.existing {
					w.Header().Add("Server-Timing", v)
				}
				traced.ServeHTTP(w, req)
			})

			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))

			assert.Equal(t, http.StatusOK, rec.Code)

			spans := recorder.GetQueuedSpans()
			require.Len(t, spans, 1)
			span := spans[0]

			assert.Equal(t, tc.expected(instana.FormatID(span.TraceID)), rec.Header().Values("Server-Timing"))

			// back-end trace propagation is not affected by the setting
			assert.Equal(t, instana.FormatID(span.TraceID), rec.Header().Get(instana.FieldT))
			assert.Equal(t, instana.FormatID(span.SpanID), rec.Header().Get(instana.FieldS))
			assert.Equal(t, "1", rec.Header().Get(instana.FieldL))
			assert.Contains(t, rec.Header().Get(w3ctrace.TraceParentHeader), instana.FormatID(span.SpanID))
		})
	}
}

func TestTracingHandlerFunc_ServerTiming_DisabledViaEnv(t *testing.T) {
	t.Setenv("INSTANA_TRACING_DISABLE_SERVER_TIMING", "true")

	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "test-handler", "/", func(w http.ResponseWriter, req *http.Request) {
		fmt.Fprintln(w, "Ok")
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test", nil))

	assert.Empty(t, rec.Header().Values("Server-Timing"))
	assert.NotEmpty(t, rec.Header().Get(instana.FieldT))
}

func TestTracingHandlerFunc_PanicHandling(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	h := instana.TracingNamedHandlerFunc(c, "test", "/test", func(w http.ResponseWriter, req *http.Request) {
		panic("something went wrong")
	})

	rec := httptest.NewRecorder()
	assert.Panics(t, func() {
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/test?q=term", nil))
	})

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 2)

	span, logSpan := spans[0], spans[1]
	assert.Equal(t, 1, span.Ec)
	assert.EqualValues(t, instana.EntrySpanKind, span.Kind)
	assert.False(t, span.Synthetic)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Status:  http.StatusInternalServerError,
		Method:  "GET",
		Host:    "example.com",
		Path:    "/test",
		Params:  "q=term",
		RouteID: "test",
		Error:   "something went wrong",
	}, data.Tags)

	assert.Equal(t, span.TraceID, logSpan.TraceID)
	assert.Equal(t, span.SpanID, logSpan.ParentID)
	assert.Equal(t, "log.go", logSpan.Name)

	// assert that log message has been recorded within the span interval
	assert.GreaterOrEqual(t, logSpan.Timestamp, span.Timestamp)
	assert.LessOrEqual(t, logSpan.Duration, span.Duration)

	require.IsType(t, instana.LogSpanData{}, logSpan.Data)
	logData := logSpan.Data.(instana.LogSpanData)

	assert.Equal(t, instana.LogSpanTags{
		Level:   "ERROR",
		Message: `error: "something went wrong"`,
	}, logData.Tags)
}

func TestRoundTripper(t *testing.T) {
	recorder := instana.NewTestRecorder()
	opts := &instana.Options{
		Service: TestServiceName,
		Tracer: instana.TracerOptions{
			CollectableHTTPHeaders: []string{"x-custom-header-1", "x-custom-header-2"},
		},
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	}
	c := instana.InitCollector(opts)
	defer instana.ShutdownCollector()

	parentSpan := c.StartSpan("parent")

	var traceIDHeader, spanIDHeader string
	rt := instana.RoundTripper(c.LegacySensor(), testRoundTripper(func(req *http.Request) (*http.Response, error) {
		traceIDHeader = req.Header.Get(instana.FieldT)
		spanIDHeader = req.Header.Get(instana.FieldS)

		return &http.Response{
			Status:     http.StatusText(http.StatusNotImplemented),
			StatusCode: http.StatusNotImplemented,
			Header: http.Header{
				"X-Response":        []string{"true"},
				"X-Custom-Header-2": []string{"response"},
			},
		}, nil
	}))

	ctx := instana.ContextWithSpan(context.Background(), parentSpan)
	req := httptest.NewRequest("GET", "http://user:password@example.com/hello?q=term&sensitive_key=s3cr3t&myPassword=qwerty&SECRET_VALUE=1", nil)
	req.Header.Set("X-Custom-Header-1", "request")
	req.Header.Set("Authorization", "Basic blah")

	_, err := rt.RoundTrip(req.WithContext(ctx))
	require.NoError(t, err)

	parentSpan.Finish()

	spans := recorder.GetQueuedSpans()
	require.GreaterOrEqual(t, len(spans), 2)

	cSpan, pSpan := spans[0], spans[len(spans)-1]
	assert.Equal(t, 1, cSpan.Ec)
	assert.EqualValues(t, instana.ExitSpanKind, cSpan.Kind)

	assert.Equal(t, pSpan.TraceID, cSpan.TraceID)
	assert.Equal(t, pSpan.SpanID, cSpan.ParentID)

	assert.Equal(t, instana.FormatID(cSpan.TraceID), traceIDHeader)
	assert.Equal(t, instana.FormatID(cSpan.SpanID), spanIDHeader)

	require.IsType(t, instana.HTTPSpanData{}, cSpan.Data)
	data := cSpan.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Method: "GET",
		Status: http.StatusNotImplemented,
		URL:    "http://example.com/hello",
		Params: "SECRET_VALUE=%3Credacted%3E&myPassword=%3Credacted%3E&q=term&sensitive_key=%3Credacted%3E",
		Headers: map[string]string{
			"x-custom-header-1": "request",
			"x-custom-header-2": "response",
		},
		Error: http.StatusText(http.StatusNotImplemented),
	}, data.Tags)
}

func TestRoundTripper_WithoutParentSpan(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		// These fields will be present, as an exit span would be created
		// However the exit spans will not be recorded, as they are discarded before sending to the agent.
		assert.NotEmpty(t, req.Header.Get(instana.FieldT))
		assert.NotEmpty(t, req.Header.Get(instana.FieldS))

		return &http.Response{
			Status:     http.StatusText(http.StatusNotImplemented),
			StatusCode: http.StatusNotImplemented,
		}, nil
	}))

	resp, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/hello", nil))
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)

	assert.Empty(t, recorder.GetQueuedSpans())
}

func TestRoundTripper_AllowRootExitSpan(t *testing.T) {

	os.Setenv("INSTANA_ALLOW_ROOT_EXIT_SPAN", "1")
	defer func() {
		os.Unsetenv("INSTANA_ALLOW_ROOT_EXIT_SPAN")
	}()

	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		// These fields will be present as an exit span would be created
		assert.NotEmpty(t, req.Header.Get(instana.FieldT))
		assert.NotEmpty(t, req.Header.Get(instana.FieldS))

		return &http.Response{
			Status:     http.StatusText(http.StatusNotImplemented),
			StatusCode: http.StatusNotImplemented,
		}, nil
	}))

	resp, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/hello", nil))
	require.NoError(t, err)
	assert.Equal(t, http.StatusNotImplemented, resp.StatusCode)

	// the spans are present in the recorder as INSTANA_ALLOW_ROOT_EXIT_SPAN is configured
	spans := recorder.GetQueuedSpans()
	require.GreaterOrEqual(t, len(spans), 1)
	span := spans[0]
	assert.Equal(t, 1, span.Ec)
	assert.EqualValues(t, instana.ExitSpanKind, span.Kind)
}

func TestRoundTripper_Error(t *testing.T) {
	serverErr := errors.New("something went wrong")

	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		return nil, serverErr
	}))

	ctx := instana.ContextWithSpan(context.Background(), c.Tracer().StartSpan("parent"))
	req := httptest.NewRequest("GET", "http://example.com/hello?q=term&key=s3cr3t", nil)

	_, err := rt.RoundTrip(req.WithContext(ctx))
	assert.Error(t, err)

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 2)

	span, logSpan := spans[0], spans[1]
	assert.Equal(t, 1, span.Ec)
	assert.EqualValues(t, instana.ExitSpanKind, span.Kind)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Method: "GET",
		URL:    "http://example.com/hello",
		Params: "key=%3Credacted%3E&q=term",
		Error:  "something went wrong",
	}, data.Tags)

	assert.Equal(t, span.TraceID, logSpan.TraceID)
	assert.Equal(t, span.SpanID, logSpan.ParentID)
	assert.Equal(t, "log.go", logSpan.Name)

	// assert that log message has been recorded within the span interval
	assert.GreaterOrEqual(t, logSpan.Timestamp, span.Timestamp)
	assert.LessOrEqual(t, logSpan.Duration, span.Duration)

	require.IsType(t, instana.LogSpanData{}, logSpan.Data)
	logData := logSpan.Data.(instana.LogSpanData)

	assert.Equal(t, instana.LogSpanTags{
		Level:   "ERROR",
		Message: `error.object: "something went wrong"`,
	}, logData.Tags)
}

func TestRoundTripper_DefaultTransport(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	var numCalls int
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		numCalls++

		assert.NotEmpty(t, req.Header.Get(instana.FieldT))
		assert.NotEmpty(t, req.Header.Get(instana.FieldS))

		w.Write([]byte("OK"))
	}))
	defer ts.Close()

	rt := instana.RoundTripper(c, nil)

	ctx := instana.ContextWithSpan(context.Background(), c.Tracer().StartSpan("parent"))
	req := httptest.NewRequest("GET", ts.URL+"/hello", nil)

	resp, err := rt.RoundTrip(req.WithContext(ctx))
	require.NoError(t, err)
	assert.Equal(t, http.StatusOK, resp.StatusCode)

	assert.Equal(t, 1, numCalls)

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)

	span := spans[0]
	assert.Equal(t, 0, span.Ec)
	assert.EqualValues(t, instana.ExitSpanKind, span.Kind)

	require.IsType(t, instana.HTTPSpanData{}, span.Data)
	data := span.Data.(instana.HTTPSpanData)

	assert.Equal(t, instana.HTTPSpanTags{
		Status: http.StatusOK,
		Method: "GET",
		URL:    ts.URL + "/hello",
	}, data.Tags)
}

type testRoundTripper func(*http.Request) (*http.Response, error)

func (rt testRoundTripper) RoundTrip(req *http.Request) (*http.Response, error) {
	return rt(req)
}

type alwaysReadyClient struct{}

func (alwaysReadyClient) Ready() bool                                       { return true }
func (alwaysReadyClient) SendMetrics(data acceptor.Metrics) error           { return nil }
func (alwaysReadyClient) SendEvent(event *instana.EventData) error          { return nil }
func (alwaysReadyClient) SendSpans(spans []instana.Span) error              { return nil }
func (alwaysReadyClient) SendProfiles(profiles []autoprofile.Profile) error { return nil }
func (alwaysReadyClient) Flush(context.Context) error                       { return nil }

// responseWriterUnwrapper mirrors the private interface used by
// http.ResponseController — declared here so the tests can assert on Unwrap()
// without accessing the unexported statusCodeRecorder directly.
type responseWriterUnwrapper interface {
	Unwrap() http.ResponseWriter
}

// TestTracingHandlerFunc_WrappedWriter_Unwrap verifies that the ResponseWriter
// handed to the user handler by TracingHandlerFunc implements Unwrap(), and
// that Unwrap() returns the exact original writer — enabling http.ResponseController
// to discover optional capabilities (Flush, SetWriteDeadline, etc.) on the real
// underlying writer through the chain.
func TestTracingHandlerFunc_WrappedWriter_Unwrap(t *testing.T) {
	tests := map[string]struct {
		inner          http.ResponseWriter // passed to ServeHTTP as the outer writer
		wantUnwrap     bool                // must implement Unwrap()
		assertUnwrapFn func(t *testing.T, got http.ResponseWriter, outer http.ResponseWriter)
	}{
		"implements Unwrap and returns the original writer (plain recorder)": {
			inner:      httptest.NewRecorder(),
			wantUnwrap: true,
			assertUnwrapFn: func(t *testing.T, got http.ResponseWriter, outer http.ResponseWriter) {
				assert.Same(t, outer, got, "Unwrap() must return the exact writer passed to ServeHTTP")
			},
		},
		"implements Unwrap and returns the original writer (custom flushing writer)": {
			inner:      &testFlushingWriter{},
			wantUnwrap: true,
			assertUnwrapFn: func(t *testing.T, got http.ResponseWriter, outer http.ResponseWriter) {
				assert.Same(t, outer, got, "Unwrap() must return the exact writer passed to ServeHTTP")
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			c := instana.InitCollector(&instana.Options{
				AgentClient: alwaysReadyClient{},
				Recorder:    instana.NewTestRecorder(),
			})
			defer instana.ShutdownCollector()

			var capturedWriter http.ResponseWriter

			h := instana.TracingHandlerFunc(c, "/", func(w http.ResponseWriter, _ *http.Request) {
				capturedWriter = w
				w.WriteHeader(http.StatusOK)
			})

			req := httptest.NewRequest(http.MethodGet, "/", nil)
			h.ServeHTTP(tc.inner, req)

			require.NotNil(t, capturedWriter, "handler must have been called")

			unwrapper, ok := capturedWriter.(responseWriterUnwrapper)
			require.Equal(t, tc.wantUnwrap, ok, "Unwrap() presence mismatch")

			if ok {
				tc.assertUnwrapFn(t, unwrapper.Unwrap(), tc.inner)
			}
		})
	}
}

// TestTracingHandlerFunc_WrappedWriter_Unwrap_EnablesFlush verifies the
// concrete end-to-end benefit of Unwrap(): http.ResponseController.Flush()
// called inside the user handler must succeed and reach the real inner writer
// when it implements http.Flusher — even though the instana wrapper itself
// does not implement http.Flusher directly.
func TestTracingHandlerFunc_WrappedWriter_Unwrap_EnablesFlush(t *testing.T) {
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    instana.NewTestRecorder(),
	})
	defer instana.ShutdownCollector()

	inner := &testFlushingWriter{}

	h := instana.TracingHandlerFunc(c, "/stream", func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		err := rc.Flush()
		assert.NoError(t, err, "Flush() must succeed via the Unwrap() chain")
	})

	req := httptest.NewRequest(http.MethodGet, "/stream", nil)
	h.ServeHTTP(inner, req)

	assert.True(t, inner.flushed, "Flush() must have reached the inner writer through Unwrap()")
}

// TestTracingHandlerFunc_WrappedWriter_Unwrap_ErrNotSupportedWhenInnerLacks verifies
// that when the inner writer has no Flush support, ResponseController correctly
// returns ErrNotSupported instead of panicking — because Unwrap() exposes the
// real writer and the controller can make the right decision.
func TestTracingHandlerFunc_WrappedWriter_Unwrap_ErrNotSupportedWhenInnerLacks(t *testing.T) {
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    instana.NewTestRecorder(),
	})
	defer instana.ShutdownCollector()

	h := instana.TracingHandlerFunc(c, "/", func(w http.ResponseWriter, _ *http.Request) {
		rc := http.NewResponseController(w)
		err := rc.Flush()
		assert.ErrorIs(t, err, http.ErrNotSupported,
			"Flush() must return ErrNotSupported when the inner writer does not support it")
	})

	req := httptest.NewRequest(http.MethodGet, "/", nil)
	// testNonFlushingWriter is a bare ResponseWriter with no optional capabilities.
	h.ServeHTTP(&testNonFlushingWriter{}, req)
}

// testNonFlushingWriter is a bare-minimum http.ResponseWriter with no optional
// capabilities (no Flush, no deadlines). Used to verify that ResponseController
// returns ErrNotSupported when the inner writer cannot flush.
type testNonFlushingWriter struct{ header http.Header }

func (w *testNonFlushingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *testNonFlushingWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *testNonFlushingWriter) WriteHeader(int)             {}

// testFlushingWriter is a minimal http.ResponseWriter that also implements
// http.Flusher, used to verify the Unwrap() → Flush() chain end-to-end.
type testFlushingWriter struct {
	header  http.Header
	flushed bool
}

func (w *testFlushingWriter) Header() http.Header {
	if w.header == nil {
		w.header = make(http.Header)
	}
	return w.header
}
func (w *testFlushingWriter) Write(b []byte) (int, error) { return len(b), nil }
func (w *testFlushingWriter) WriteHeader(int)             {}
func (w *testFlushingWriter) Flush()                      { w.flushed = true }

// ── HTTP 4xx exit span error classification tests ────────────────────────────

func TestRoundTripper_4xxNotErrorByDefault(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	parentSpan := c.Tracer().StartSpan("parent")

	rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     "404 Not Found",
			StatusCode: http.StatusNotFound,
			Header:     http.Header{},
		}, nil
	}))

	ctx := instana.ContextWithSpan(context.Background(), parentSpan)
	_, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/users/42", nil).WithContext(ctx))
	require.NoError(t, err)
	parentSpan.Finish()

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 2)

	exitSpan := spans[0]
	assert.Equal(t, 0, exitSpan.Ec, "default: 4xx must not be an error")
	assert.EqualValues(t, instana.ExitSpanKind, exitSpan.Kind)

	data := exitSpan.Data.(instana.HTTPSpanData)
	assert.Empty(t, data.Tags.Error, "default: http.error must not be set for 4xx")
}

func TestRoundTripper_ClassifyAll4xxAsErrors(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
		Tracer: instana.TracerOptions{
			HTTP: struct{ Exit instana.HTTPExitSettings }{
				Exit: instana.HTTPExitSettings{ClassifyAll4xxAsErrors: true},
			},
		},
	})
	defer instana.ShutdownCollector()

	for _, statusCode := range []int{400, 401, 403, 404, 422, 499} {
		t.Run(fmt.Sprintf("status %d marked as error", statusCode), func(t *testing.T) {
			recorder.GetQueuedSpans() // flush

			parentSpan := c.Tracer().StartSpan("parent")

			rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
					StatusCode: statusCode,
					Header:     http.Header{},
				}, nil
			}))

			ctx := instana.ContextWithSpan(context.Background(), parentSpan)
			_, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/resource", nil).WithContext(ctx))
			require.NoError(t, err)
			parentSpan.Finish()

			spans := recorder.GetQueuedSpans()
			require.GreaterOrEqual(t, len(spans), 2)

			exitSpan := spans[0]
			assert.Equal(t, 1, exitSpan.Ec, "classify-all-4xx: span.ec must be 1 for status %d", statusCode)
			assert.EqualValues(t, instana.ExitSpanKind, exitSpan.Kind)

			data := exitSpan.Data.(instana.HTTPSpanData)
			assert.Equal(t,
				fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
				data.Tags.Error,
				"classify-all-4xx: http.error must be '<code> <text>'",
			)
		})
	}
}

func TestRoundTripper_ClassifyAll4xxAsErrors_EntrySpanUnaffected(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
		Tracer: instana.TracerOptions{
			HTTP: struct{ Exit instana.HTTPExitSettings }{
				Exit: instana.HTTPExitSettings{ClassifyAll4xxAsErrors: true},
			},
		},
	})
	defer instana.ShutdownCollector()

	h := instana.TracingHandlerFunc(c, "/", func(w http.ResponseWriter, req *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/resource", nil))

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 1)

	entrySpan := spans[0]
	assert.Equal(t, 0, entrySpan.Ec, "entry span must never be an error for 4xx even with classify-all enabled")
	assert.EqualValues(t, instana.EntrySpanKind, entrySpan.Kind)
}

func TestRoundTripper_ClassifyAsErrors_SpecificCodes(t *testing.T) {
	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
		Tracer: instana.TracerOptions{
			HTTP: struct{ Exit instana.HTTPExitSettings }{
				Exit: instana.HTTPExitSettings{ClassifyAsErrors: []int{401, 403}},
			},
		},
	})
	defer instana.ShutdownCollector()

	tests := []struct {
		statusCode  int
		expectError bool
	}{
		{http.StatusUnauthorized, true},         // 401 — in list
		{http.StatusForbidden, true},            // 403 — in list
		{http.StatusNotFound, false},            // 404 — not in list
		{http.StatusUnprocessableEntity, false}, // 422 — not in list
	}

	for _, tc := range tests {
		t.Run(fmt.Sprintf("status %d", tc.statusCode), func(t *testing.T) {
			recorder.GetQueuedSpans() // flush

			parentSpan := c.Tracer().StartSpan("parent")

			rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					Status:     fmt.Sprintf("%d %s", tc.statusCode, http.StatusText(tc.statusCode)),
					StatusCode: tc.statusCode,
					Header:     http.Header{},
				}, nil
			}))

			ctx := instana.ContextWithSpan(context.Background(), parentSpan)
			_, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/resource", nil).WithContext(ctx))
			require.NoError(t, err)
			parentSpan.Finish()

			spans := recorder.GetQueuedSpans()
			require.GreaterOrEqual(t, len(spans), 2)

			exitSpan := spans[0]
			data := exitSpan.Data.(instana.HTTPSpanData)

			if tc.expectError {
				assert.Equal(t, 1, exitSpan.Ec, "status %d should be an error", tc.statusCode)
				assert.Equal(t,
					fmt.Sprintf("%d %s", tc.statusCode, http.StatusText(tc.statusCode)),
					data.Tags.Error,
				)
			} else {
				assert.Equal(t, 0, exitSpan.Ec, "status %d should not be an error", tc.statusCode)
				assert.Empty(t, data.Tags.Error)
			}
		})
	}
}

func TestRoundTripper_ClassifyAsErrors_TakesPrecedenceOverClassifyAll(t *testing.T) {
	recorder := instana.NewTestRecorder()
	// Both keys set: classify-as-errors=[401,403], classify-all=true
	// Only 401 and 403 should be errors; 404 must NOT be.
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
		Tracer: instana.TracerOptions{
			HTTP: struct{ Exit instana.HTTPExitSettings }{
				Exit: instana.HTTPExitSettings{
					ClassifyAll4xxAsErrors: true,
					ClassifyAsErrors:       []int{401, 403},
				},
			},
		},
	})
	defer instana.ShutdownCollector()

	parentSpan := c.Tracer().StartSpan("parent")

	rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     "404 Not Found",
			StatusCode: http.StatusNotFound,
			Header:     http.Header{},
		}, nil
	}))

	ctx := instana.ContextWithSpan(context.Background(), parentSpan)
	_, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/users/42", nil).WithContext(ctx))
	require.NoError(t, err)
	parentSpan.Finish()

	spans := recorder.GetQueuedSpans()
	require.Len(t, spans, 2)

	exitSpan := spans[0]
	assert.Equal(t, 0, exitSpan.Ec, "classify-as-errors takes precedence: 404 not in list must not be an error")

	data := exitSpan.Data.(instana.HTTPSpanData)
	assert.Empty(t, data.Tags.Error)
}

func TestRoundTripper_5xxAlwaysErrorRegardlessOf4xxConfig(t *testing.T) {
	for _, statusCode := range []int{500, 501, 503} {
		t.Run(fmt.Sprintf("status %d", statusCode), func(t *testing.T) {
			recorder := instana.NewTestRecorder()
			c := instana.InitCollector(&instana.Options{
				AgentClient: alwaysReadyClient{},
				Recorder:    recorder,
			})
			defer instana.ShutdownCollector()

			parentSpan := c.Tracer().StartSpan("parent")

			rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
				return &http.Response{
					Status:     fmt.Sprintf("%d %s", statusCode, http.StatusText(statusCode)),
					StatusCode: statusCode,
					Header:     http.Header{},
				}, nil
			}))

			ctx := instana.ContextWithSpan(context.Background(), parentSpan)
			_, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/resource", nil).WithContext(ctx))
			require.NoError(t, err)
			parentSpan.Finish()

			spans := recorder.GetQueuedSpans()
			require.GreaterOrEqual(t, len(spans), 2)

			exitSpan := spans[0]
			assert.Equal(t, 1, exitSpan.Ec, "5xx must always set ec=1 on exit spans")
			assert.EqualValues(t, instana.ExitSpanKind, exitSpan.Kind)

			data := exitSpan.Data.(instana.HTTPSpanData)
			assert.Equal(t, statusCode, data.Tags.Status)
			assert.Equal(t, http.StatusText(statusCode), data.Tags.Error,
				"5xx must populate http.error with the status text")
		})
	}
}

func TestRoundTripper_ClassifyAll4xxAsErrors_EnvVar(t *testing.T) {
	t.Setenv("INSTANA_TRACING_HTTP_EXIT_CLASSIFY_ALL_4XX_AS_ERRORS", "true")

	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	parentSpan := c.Tracer().StartSpan("parent")

	rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     "404 Not Found",
			StatusCode: http.StatusNotFound,
			Header:     http.Header{},
		}, nil
	}))

	ctx := instana.ContextWithSpan(context.Background(), parentSpan)
	_, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/users/42", nil).WithContext(ctx))
	require.NoError(t, err)
	parentSpan.Finish()

	spans := recorder.GetQueuedSpans()
	require.GreaterOrEqual(t, len(spans), 2)

	exitSpan := spans[0]
	assert.Equal(t, 1, exitSpan.Ec, "env var classify-all-4xx: 404 must be an error")
	assert.Equal(t, "404 Not Found", exitSpan.Data.(instana.HTTPSpanData).Tags.Error)
}

func TestRoundTripper_ClassifyAsErrors_EnvVar(t *testing.T) {
	t.Setenv("INSTANA_TRACING_HTTP_EXIT_CLASSIFY_AS_ERRORS", "401,403")

	recorder := instana.NewTestRecorder()
	c := instana.InitCollector(&instana.Options{
		AgentClient: alwaysReadyClient{},
		Recorder:    recorder,
	})
	defer instana.ShutdownCollector()

	// 401 should be error
	parentSpan := c.Tracer().StartSpan("parent")
	rt := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     "401 Unauthorized",
			StatusCode: http.StatusUnauthorized,
			Header:     http.Header{},
		}, nil
	}))
	ctx := instana.ContextWithSpan(context.Background(), parentSpan)
	_, err := rt.RoundTrip(httptest.NewRequest("GET", "http://example.com/orders", nil).WithContext(ctx))
	require.NoError(t, err)
	parentSpan.Finish()

	spans := recorder.GetQueuedSpans()
	require.GreaterOrEqual(t, len(spans), 2)
	assert.Equal(t, 1, spans[0].Ec, "401 must be an error when in classify-as-errors list")
	assert.Equal(t, "401 Unauthorized", spans[0].Data.(instana.HTTPSpanData).Tags.Error)

	recorder.GetQueuedSpans() // flush

	// 404 should NOT be error
	parentSpan2 := c.Tracer().StartSpan("parent")
	rt2 := instana.RoundTripper(c, testRoundTripper(func(req *http.Request) (*http.Response, error) {
		return &http.Response{
			Status:     "404 Not Found",
			StatusCode: http.StatusNotFound,
			Header:     http.Header{},
		}, nil
	}))
	ctx2 := instana.ContextWithSpan(context.Background(), parentSpan2)
	_, err = rt2.RoundTrip(httptest.NewRequest("GET", "http://example.com/users/42", nil).WithContext(ctx2))
	require.NoError(t, err)
	parentSpan2.Finish()

	spans2 := recorder.GetQueuedSpans()
	require.GreaterOrEqual(t, len(spans2), 2)
	assert.Equal(t, 0, spans2[0].Ec, "404 must NOT be an error when not in classify-as-errors list")
	assert.Empty(t, spans2[0].Data.(instana.HTTPSpanData).Tags.Error)
}
