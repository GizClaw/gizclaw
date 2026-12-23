package gizclaw

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"

	"github.com/gofiber/fiber/v2"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/internal/observability"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/ai/openaiapi"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/system/apikey"
	"github.com/GizClaw/gizclaw-go/pkgs/gizlog"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/GizClaw/gizclaw-go/pkgs/store/kv"
)

type slogCapture struct {
	mu      sync.Mutex
	records []slog.Record
}

func (h *slogCapture) Enabled(context.Context, slog.Level) bool { return true }
func (h *slogCapture) WithAttrs([]slog.Attr) slog.Handler       { return h }
func (h *slogCapture) WithGroup(string) slog.Handler            { return h }
func (h *slogCapture) Handle(_ context.Context, record slog.Record) error {
	h.mu.Lock()
	h.records = append(h.records, record.Clone())
	h.mu.Unlock()
	return nil
}

func captureSlog(t *testing.T) *slogCapture {
	t.Helper()
	handler := &slogCapture{}
	previous := slog.Default()
	slog.SetDefault(slog.New(handler))
	t.Cleanup(func() { slog.SetDefault(previous) })
	return handler
}

func TestObserveHTTPHandlerLogsSafeDomainErrorAndRequestID(t *testing.T) {
	capture := captureSlog(t)
	handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		outcome := observability.FromContext(r.Context())
		outcome.SetOperation("createWorkspace")
		outcome.SetRoute("/workspaces")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"INVALID_WORKSPACE","message":"secret provider text"}}`))
	}), httpObservationOptions{surface: observability.SurfaceAdminHTTP, peerPublicKey: "peer-key", peerRole: "admin"})

	req := httptest.NewRequest(http.MethodPost, "/workspaces?token=secret", strings.NewReader("prompt-secret"))
	req.Header.Set(requestIDHeader, "request-1")
	req.Header.Set("Authorization", "Bearer credential-secret")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest || !requestIDRE.MatchString(rec.Header().Get(requestIDHeader)) {
		t.Fatalf("response = (%d, %q)", rec.Code, rec.Header().Get(requestIDHeader))
	}
	record, attrs := onlyCapturedRecord(t, capture)
	if record.Level != slog.LevelWarn || record.Message != observability.CompletionMessage {
		t.Fatalf("record = (%v, %q)", record.Level, record.Message)
	}
	for key, want := range map[string]any{
		"transport": "http", "surface": "admin-http", "operation": "createWorkspace",
		"route": "/workspaces", "method": "POST", "status": int64(400), "status_class": "4xx",
		"result": "client_error", "error_code": "INVALID_WORKSPACE", "request_id": rec.Header().Get(requestIDHeader),
		"peer_public_key": "peer-key", "peer_role": "admin",
	} {
		if got := attrs[key]; got != want {
			t.Errorf("%s = %#v, want %#v", key, got, want)
		}
	}
	var text strings.Builder
	text.WriteString(record.Message)
	for key, value := range attrs {
		text.WriteString(key)
		text.WriteByte('=')
		text.WriteString(fmt.Sprint(value))
	}
	for _, secret := range []string{"credential-secret", "provider text", "prompt-secret", "token=secret"} {
		if strings.Contains(text.String(), secret) {
			t.Errorf("record contains sensitive value %q", secret)
		}
	}
}

func TestObserveOpenAIHandlerUsesClosedRouteAndOperationLabels(t *testing.T) {
	keyPair, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatalf("GenerateKeyPair() error = %v", err)
	}
	tests := []struct {
		method    string
		path      string
		operation string
	}{
		{method: http.MethodGet, path: "/v1/models", operation: "listModels"},
		{method: http.MethodPost, path: "/v1/chat/completions", operation: "createChatCompletion"},
		{method: http.MethodPost, path: "/v1/audio/speech", operation: "createSpeech"},
		{method: http.MethodPost, path: "/v1/audio/transcriptions", operation: "createTranscription"},
		{method: http.MethodGet, path: "/v1/voices", operation: "listVoices"},
	}
	for _, test := range tests {
		t.Run(test.operation, func(t *testing.T) {
			capture := captureSlog(t)
			handler := observeHTTPHandler(
				newOpenAIHTTPHandler(&openaiapi.Server{Caller: keyPair.Public}),
				httpObservationOptions{surface: observability.SurfaceServerPublic},
			)
			request := httptest.NewRequest(test.method, test.path, nil)
			if test.method == http.MethodPost {
				request.Header.Set("Content-Type", "application/json")
			}
			handler.ServeHTTP(httptest.NewRecorder(), request)

			_, attrs := onlyCapturedRecord(t, capture)
			if attrs["route"] != test.path || attrs["operation"] != test.operation {
				t.Fatalf("OpenAI observation attrs = %#v", attrs)
			}
		})
	}
	t.Run("unsupported", func(t *testing.T) {
		capture := captureSlog(t)
		handler := observeHTTPHandler(
			newOpenAIHTTPHandler(&openaiapi.Server{Caller: keyPair.Public}),
			httpObservationOptions{surface: observability.SurfaceServerPublic},
		)
		handler.ServeHTTP(
			httptest.NewRecorder(),
			httptest.NewRequest(http.MethodPost, "/v1/responses/missing?token=query-secret", nil),
		)

		_, attrs := onlyCapturedRecord(t, capture)
		if attrs["route"] != "unknown" || attrs["operation"] != "unknown" {
			t.Fatalf("unsupported OpenAI observation attrs = %#v", attrs)
		}
		if attrs["request_path"] != "/v1/responses/missing" || strings.Contains(fmt.Sprint(attrs), "query-secret") {
			t.Fatalf("missing path or leaked query in observation attrs = %#v", attrs)
		}
	})
}

func TestObserveHTTPHandlerReplacesInvalidRequestID(t *testing.T) {
	capture := captureSlog(t)
	handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set(requestIDHeader, "attacker-selected-id")
		w.WriteHeader(http.StatusNoContent)
	}), httpObservationOptions{surface: observability.SurfaceServerPublic})
	req := httptest.NewRequest(http.MethodGet, "/private/raw/path", nil)
	req.Header.Set(requestIDHeader, "bad request id")
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, req)

	id := rec.Header().Get(requestIDHeader)
	if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
		t.Fatalf("generated request ID = %q", id)
	}
	_, attrs := onlyCapturedRecord(t, capture)
	if attrs["operation"] != "unknown" || attrs["route"] != "unknown" || attrs["request_id"] != id {
		t.Fatalf("attrs = %#v", attrs)
	}
}

func TestRequestIDGenerationIsConcurrentAndUnique(t *testing.T) {
	ids := make(chan string, 64)
	var group sync.WaitGroup
	for range 64 {
		group.Go(func() {
			id, err := validOrNewRequestID("", rand.Reader)
			if err != nil {
				t.Errorf("validOrNewRequestID() error = %v", err)
				return
			}
			ids <- id
		})
	}
	group.Wait()
	close(ids)
	unique := make(map[string]struct{}, 64)
	for id := range ids {
		if !regexp.MustCompile(`^[0-9a-f]{32}$`).MatchString(id) {
			t.Errorf("generated request ID = %q", id)
		}
		unique[id] = struct{}{}
	}
	if len(unique) != 64 {
		t.Fatalf("unique IDs = %d, want 64", len(unique))
	}
}

func TestPublicCORSAllowsAndExposesRequestID(t *testing.T) {
	header := make(http.Header)
	setPublicHTTPCORSHeaders(header, "https://app.example.com")
	if got := header.Get("Access-Control-Allow-Origin"); got != "https://app.example.com" {
		t.Fatalf("allow origin = %q", got)
	}
	if got := header.Get("Vary"); got != "Origin" {
		t.Fatalf("vary = %q", got)
	}
	if got := header.Get("Access-Control-Allow-Methods"); got != "GET,POST,PUT,DELETE,OPTIONS" {
		t.Fatalf("allow methods = %q", got)
	}
	if !strings.Contains(header.Get("Access-Control-Allow-Headers"), requestIDHeader) {
		t.Fatalf("allow headers = %q", header.Get("Access-Control-Allow-Headers"))
	}
	if !strings.Contains(header.Get("Access-Control-Expose-Headers"), requestIDHeader) {
		t.Fatalf("expose headers = %q", header.Get("Access-Control-Expose-Headers"))
	}
}

func TestPublicCORSWithoutOriginKeepsWildcardCompatibility(t *testing.T) {
	header := make(http.Header)
	setPublicHTTPCORSHeaders(header, "")
	if got := header.Get("Access-Control-Allow-Origin"); got != "*" {
		t.Fatalf("allow origin = %q", got)
	}
	if got := header.Get("Vary"); got != "" {
		t.Fatalf("vary = %q", got)
	}
}

func TestObserveHTTPHandlerOmitsRequestIDWhenEntropyFails(t *testing.T) {
	previousWarningAt := requestIDWarningAt.Load()
	requestIDWarningAt.Store(0)
	t.Cleanup(func() { requestIDWarningAt.Store(previousWarningAt) })
	capture := captureSlog(t)
	handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), httpObservationOptions{
		surface: observability.SurfaceServerPublic,
		entropy: failingEntropyReader{},
	})
	rec := httptest.NewRecorder()
	handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))

	if got := rec.Header().Get(requestIDHeader); got != "" {
		t.Fatalf("request ID = %q, want omitted", got)
	}
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if len(capture.records) != 1 || rec.Code != http.StatusInternalServerError {
		t.Fatalf("records = %d, status = %d; want warning and 500", len(capture.records), rec.Code)
	}
	if capture.records[0].Message != "gizclaw: request id generation failed" || capture.records[0].Level != slog.LevelWarn {
		t.Fatalf("warning = (%q, %s)", capture.records[0].Message, capture.records[0].Level)
	}

}

type failingEntropyReader struct{}

func (failingEntropyReader) Read([]byte) (int, error) {
	return 0, errors.New("secret entropy backend failure")
}

func TestObserveHTTPHandlerLogsRethrownPanic(t *testing.T) {
	capture := captureSlog(t)
	handler := observeHTTPHandler(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		panic("secret panic value")
	}), httpObservationOptions{surface: observability.SurfaceServerPublic})

	func() {
		defer func() {
			if recover() == nil {
				t.Fatal("handler did not rethrow panic")
			}
		}()
		handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/raw/private", nil))
	}()

	record, attrs := onlyCapturedRecord(t, capture)
	if record.Level != slog.LevelError || attrs["result"] != "panic" || attrs["status_class"] != "unknown" || attrs["status"] != int64(0) {
		t.Fatalf("record = (%s, %#v)", record.Level, attrs)
	}
	if attrs["route"] != "unknown" || attrs["operation"] != "unknown" {
		t.Fatalf("raw path leaked into attrs = %#v", attrs)
	}
	if strings.Contains(fmt.Sprint(attrs), "secret panic value") {
		t.Fatalf("panic value leaked into attrs = %#v", attrs)
	}
}

func TestObserveHTTPHandlerLogsCanceledRequest(t *testing.T) {
	capture := captureSlog(t)
	handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNoContent)
	}), httpObservationOptions{surface: observability.SurfaceServerPublic})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil).WithContext(ctx))

	record, attrs := onlyCapturedRecord(t, capture)
	if record.Level != slog.LevelWarn || attrs["result"] != "canceled" || attrs["status_class"] != "2xx" {
		t.Fatalf("record = (%s, %#v)", record.Level, attrs)
	}
}

func TestObserveFiberRouteUsesRegisteredTemplateAndName(t *testing.T) {
	capture := captureSlog(t)
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Use(observeFiberRoute)
	app.Get("/users/:id", func(ctx *fiber.Ctx) error {
		return ctx.SendStatus(http.StatusNoContent)
	}).Name("GetUser")
	handler := observeHTTPHandler(fiberHTTPHandler(app), httpObservationOptions{surface: observability.SurfaceAdminHTTP})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/users/private-user?token=secret", nil))

	_, attrs := onlyCapturedRecord(t, capture)
	if attrs["route"] != "/users/:id" || attrs["operation"] != "getUser" {
		t.Fatalf("attrs = %#v", attrs)
	}
}

func TestObserveFiberRouteConvertsGeneratedHandlerNameToOperationID(t *testing.T) {
	capture := captureSlog(t)
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Use(observeFiberRoute)
	app.Get("/runtime-profiles", (fiberOperationTestHandler{}).ListRuntimeProfiles)
	handler := observeHTTPHandler(fiberHTTPHandler(app), httpObservationOptions{surface: observability.SurfaceAdminHTTP})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/runtime-profiles", nil))

	_, attrs := onlyCapturedRecord(t, capture)
	if attrs["operation"] != "listRuntimeProfiles" {
		t.Fatalf("operation = %#v, want OpenAPI operation ID", attrs["operation"])
	}
}

type fiberOperationTestHandler struct{}

func (fiberOperationTestHandler) ListRuntimeProfiles(ctx *fiber.Ctx) error {
	return ctx.SendStatus(http.StatusNoContent)
}

func TestObserveFiberRouteLeavesUnknownRouteUnknown(t *testing.T) {
	capture := captureSlog(t)
	app := fiber.New(fiber.Config{DisableStartupMessage: true})
	app.Use(observeFiberRoute)
	handler := observeHTTPHandler(fiberHTTPHandler(app), httpObservationOptions{surface: observability.SurfacePeerHTTP})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/private/raw/path", nil))

	_, attrs := onlyCapturedRecord(t, capture)
	if attrs["route"] != "unknown" || attrs["operation"] != "unknown" {
		t.Fatalf("unknown route attrs = %#v", attrs)
	}
}

func TestObserveHTTPHandlerUsesRegisteredMuxFallback(t *testing.T) {
	capture := captureSlog(t)
	mux := http.NewServeMux()
	mux.HandleFunc("/openai/v1/", func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, http.StatusText(http.StatusUnauthorized), http.StatusUnauthorized)
	})
	handler := observeHTTPHandler(mux, httpObservationOptions{surface: observability.SurfaceServerPublic})
	handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodPost, "/openai/v1/chat/completions", nil))

	_, attrs := onlyCapturedRecord(t, capture)
	if attrs["route"] != "/openai/v1/" || attrs["operation"] != "openAIProxy" {
		t.Fatalf("attrs = %#v", attrs)
	}
}

func TestRegisteredHTTPOperationRejectsWrongMethod(t *testing.T) {
	if got := registeredHTTPOperation(http.MethodPut, "/gizclaw/v1/api-keys"); got != "" {
		t.Fatalf("registeredHTTPOperation() = %q, want empty", got)
	}
}

func TestObservePeerHTTPAuthAndPreflightUseAllowlistedFallback(t *testing.T) {
	tests := []struct {
		name          string
		method        string
		path          string
		wantStatus    int
		wantOperation string
	}{
		{name: "auth rejection", method: http.MethodGet, path: "/gizclaw/v1/api-keys/self", wantStatus: http.StatusUnauthorized, wantOperation: "getSelfAPIKey"},
		{name: "preflight", method: http.MethodOptions, path: "/gizclaw/v1/api-keys", wantStatus: http.StatusNoContent, wantOperation: "corsPreflight"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			capture := captureSlog(t)
			handler := observeHTTPHandler((&PeerService{}).publicHTTPHandler(nil), httpObservationOptions{surface: observability.SurfacePeerHTTP})
			recorder := httptest.NewRecorder()
			handler.ServeHTTP(recorder, httptest.NewRequest(test.method, test.path, nil))

			if recorder.Code != test.wantStatus {
				t.Fatalf("status = %d, want %d", recorder.Code, test.wantStatus)
			}
			_, attrs := onlyCapturedRecord(t, capture)
			if attrs["route"] != test.path || attrs["operation"] != test.wantOperation {
				t.Fatalf("attrs = %#v", attrs)
			}
		})
	}
}

func TestObserveHTTPHandlerMapsRepresentativeStatuses(t *testing.T) {
	tests := []struct {
		status      int
		wantLevel   slog.Level
		wantResult  string
		wantClass   string
		wantErrCode string
	}{
		{status: http.StatusOK, wantLevel: slog.LevelInfo, wantResult: "success", wantClass: "2xx"},
		{status: http.StatusNoContent, wantLevel: slog.LevelInfo, wantResult: "success", wantClass: "2xx"},
		{status: http.StatusBadRequest, wantLevel: slog.LevelWarn, wantResult: "client_error", wantClass: "4xx", wantErrCode: "HTTP_CLIENT_ERROR"},
		{status: http.StatusForbidden, wantLevel: slog.LevelWarn, wantResult: "client_error", wantClass: "4xx", wantErrCode: "HTTP_CLIENT_ERROR"},
		{status: http.StatusNotFound, wantLevel: slog.LevelWarn, wantResult: "client_error", wantClass: "4xx", wantErrCode: "HTTP_CLIENT_ERROR"},
		{status: http.StatusConflict, wantLevel: slog.LevelWarn, wantResult: "client_error", wantClass: "4xx", wantErrCode: "HTTP_CLIENT_ERROR"},
		{status: http.StatusInternalServerError, wantLevel: slog.LevelError, wantResult: "server_error", wantClass: "5xx", wantErrCode: "HTTP_SERVER_ERROR"},
	}
	for _, tc := range tests {
		t.Run(fmt.Sprint(tc.status), func(t *testing.T) {
			capture := captureSlog(t)
			handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
			}), httpObservationOptions{surface: observability.SurfaceServerPublic})
			handler.ServeHTTP(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/", nil))
			record, attrs := onlyCapturedRecord(t, capture)
			if record.Level != tc.wantLevel || attrs["result"] != tc.wantResult || attrs["status_class"] != tc.wantClass || attrs["status"] != int64(tc.status) {
				t.Fatalf("record = (%s, %#v)", record.Level, attrs)
			}
			if tc.wantErrCode == "" {
				if _, ok := attrs["error_code"]; ok {
					t.Fatalf("unexpected error_code in %#v", attrs)
				}
			} else if attrs["error_code"] != tc.wantErrCode {
				t.Fatalf("error_code = %#v, want %q", attrs["error_code"], tc.wantErrCode)
			}
		})
	}
}

func TestObserveHTTPHandlerLogsResponseWriteFailures(t *testing.T) {
	tests := []struct {
		name         string
		write        func(http.ResponseWriter)
		wantReadFrom bool
	}{
		{name: "write", write: func(writer http.ResponseWriter) {
			_, _ = writer.Write([]byte("response"))
		}},
		{name: "read from", write: func(writer http.ResponseWriter) {
			_, _ = io.Copy(writer, io.LimitReader(strings.NewReader("response"), 8))
		}, wantReadFrom: true},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			capture := captureSlog(t)
			writeErr := errors.New("secret writer failure")
			writer := &observabilityErrorWriter{header: make(http.Header), err: writeErr}
			handler := observeHTTPHandler(http.HandlerFunc(func(response http.ResponseWriter, _ *http.Request) {
				test.write(response)
			}), httpObservationOptions{surface: observability.SurfaceServerPublic})
			handler.ServeHTTP(writer, httptest.NewRequest(http.MethodGet, "/", nil))
			if got := writer.readFromCalls > 0; got != test.wantReadFrom {
				t.Fatalf("ReadFrom called = %v, want %v; Write calls = %d", got, test.wantReadFrom, writer.writeCalls)
			}

			record, attrs := onlyCapturedRecord(t, capture)
			if record.Level != slog.LevelError || attrs["result"] != "transport_error" || attrs["status"] != int64(http.StatusOK) {
				t.Fatalf("record = (%s, %#v)", record.Level, attrs)
			}
			if strings.Contains(fmt.Sprint(attrs), writeErr.Error()) {
				t.Fatalf("write error leaked into attrs: %#v", attrs)
			}
		})
	}
}

func TestObserveHTTPHandlerLeavesMalformedAndOversizedErrorsUnchanged(t *testing.T) {
	tests := []struct {
		name string
		body string
	}{
		{name: "malformed", body: `{"error":`},
		{name: "oversized", body: `{"error":{"code":"SECRET_CODE","message":"` + strings.Repeat("x", maxObservedResponseBytes) + `"}}`},
		{name: "unsafe code", body: `{"error":{"code":"SECRET/code","message":"private"}}`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			capture := captureSlog(t)
			handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusBadRequest)
				_, _ = w.Write([]byte(tc.body))
			}), httpObservationOptions{surface: observability.SurfaceServerPublic})
			rec := httptest.NewRecorder()
			handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/", nil))
			if got := rec.Body.String(); got != tc.body {
				t.Fatalf("body changed: got %q want %q", got, tc.body)
			}
			_, attrs := onlyCapturedRecord(t, capture)
			if attrs["error_code"] != "HTTP_CLIENT_ERROR" {
				t.Fatalf("attrs = %#v", attrs)
			}
			for _, secret := range []string{"SECRET_CODE", "SECRET/code", "private"} {
				if strings.Contains(fmt.Sprint(attrs), secret) {
					t.Fatalf("attrs contain %q: %#v", secret, attrs)
				}
			}
		})
	}
}

func TestObserveHTTPHandlerPreservesOptionalWriterInterfaces(t *testing.T) {
	capture := captureSlog(t)
	handler := observeHTTPHandler(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		for name, ok := range map[string]bool{
			"flusher":    implementsWriter[http.Flusher](writer),
			"hijacker":   implementsWriter[http.Hijacker](writer),
			"readerFrom": implementsWriter[io.ReaderFrom](writer),
			"pusher":     implementsWriter[http.Pusher](writer),
		} {
			if !ok {
				t.Errorf("wrapped writer lost %s", name)
			}
		}
		writer.Header().Set("Content-Type", "application/json")
		writer.WriteHeader(http.StatusBadRequest)
		_, _ = io.Copy(writer, strings.NewReader(`{"error":{"code":"INVALID_REQUEST","message":"private"}}`))
	}), httpObservationOptions{surface: observability.SurfaceServerPublic})
	all := newObservabilityAllWriter()
	handler.ServeHTTP(all, httptest.NewRequest(http.MethodGet, "/", nil))
	if got := all.body.String(); got != `{"error":{"code":"INVALID_REQUEST","message":"private"}}` {
		t.Fatalf("response body = %q", got)
	}
	_, attrs := onlyCapturedRecord(t, capture)
	if attrs["error_code"] != "INVALID_REQUEST" {
		t.Fatalf("attrs = %#v", attrs)
	}

	minimal := &observabilityMinimalWriter{header: make(http.Header)}
	observeHTTPHandler(http.HandlerFunc(func(writer http.ResponseWriter, _ *http.Request) {
		if implementsWriter[http.Flusher](writer) || implementsWriter[http.Hijacker](writer) || implementsWriter[io.ReaderFrom](writer) || implementsWriter[http.Pusher](writer) {
			t.Error("wrapped minimal writer gained an optional interface")
		}
	}), httpObservationOptions{surface: observability.SurfaceServerPublic}).ServeHTTP(minimal, httptest.NewRequest(http.MethodGet, "/", nil))
}

func implementsWriter[T any](value any) bool {
	_, ok := value.(T)
	return ok
}

type observabilityMinimalWriter struct {
	header http.Header
	status int
	body   bytes.Buffer
}

func (w *observabilityMinimalWriter) Header() http.Header { return w.header }
func (w *observabilityMinimalWriter) WriteHeader(status int) {
	w.status = status
}
func (w *observabilityMinimalWriter) Write(body []byte) (int, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.Write(body)
}

type observabilityAllWriter struct {
	*observabilityMinimalWriter
}

func newObservabilityAllWriter() *observabilityAllWriter {
	return &observabilityAllWriter{observabilityMinimalWriter: &observabilityMinimalWriter{header: make(http.Header)}}
}

func (*observabilityAllWriter) Flush() {}
func (*observabilityAllWriter) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	return nil, nil, errors.New("not connected")
}
func (w *observabilityAllWriter) ReadFrom(reader io.Reader) (int64, error) {
	if w.status == 0 {
		w.status = http.StatusOK
	}
	return w.body.ReadFrom(reader)
}
func (*observabilityAllWriter) Push(string, *http.PushOptions) error { return nil }

type observabilityErrorWriter struct {
	header        http.Header
	err           error
	writeCalls    int
	readFromCalls int
}

func (w *observabilityErrorWriter) Header() http.Header { return w.header }
func (*observabilityErrorWriter) WriteHeader(int)       {}
func (w *observabilityErrorWriter) Write([]byte) (int, error) {
	w.writeCalls++
	return 0, w.err
}
func (w *observabilityErrorWriter) ReadFrom(io.Reader) (int64, error) {
	w.readFromCalls++
	return 0, w.err
}

func onlyCapturedRecord(t *testing.T, capture *slogCapture) (slog.Record, map[string]any) {
	t.Helper()
	capture.mu.Lock()
	defer capture.mu.Unlock()
	if len(capture.records) != 1 {
		t.Fatalf("records = %d, want 1", len(capture.records))
	}
	record := capture.records[0]
	attrs := make(map[string]any)
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value.Any()
		return true
	})
	return record, attrs
}

func TestObserveHTTPHandlerTrustsOnlyInternalEdgeIDs(t *testing.T) {
	forwarded := strings.Repeat("a", 32)
	for _, trusted := range []bool{false, true} {
		var downstream string
		handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			downstream = gizlog.RequestID(r.Context())
			w.WriteHeader(http.StatusNoContent)
		}), httpObservationOptions{trustedEdge: trusted})
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set(requestIDHeader, forwarded)
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if downstream != rec.Header().Get(requestIDHeader) || !requestIDRE.MatchString(downstream) || (downstream == forwarded) != trusted {
			t.Fatalf("trusted=%v downstream=%q response=%q", trusted, downstream, rec.Header().Get(requestIDHeader))
		}
	}
}

func TestHTTPAPIKeyIdentityReachesDownstreamAndCompletion(t *testing.T) {
	capture := captureSlog(t)
	keys := apikey.NewServer(kv.NewMemory(nil))
	owner, err := giznet.GenerateKeyPair()
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"first", "second"} {
		key, err := keys.Create(t.Context(), owner.Public.String(), name, false)
		if err != nil {
			t.Fatal(err)
		}
		handler := observeHTTPHandler(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			principal, ok := authenticateHTTPAPIKey(w, r, keys)
			if !ok {
				t.Error("authentication failed")
				return
			}
			if gizlog.PeerPublicKey(r.Context()) != owner.Public.String() || gizlog.APIKeyName(r.Context()) != principal.Key.Name || !requestIDRE.MatchString(gizlog.RequestID(r.Context())) {
				t.Errorf("lost request identity")
			}
			w.WriteHeader(http.StatusNoContent)
		}), httpObservationOptions{trustedEdge: true})
		req := httptest.NewRequest(http.MethodGet, "/", nil)
		req.Header.Set("Authorization", "Bearer "+key.Secret)
		req.Header.Set(gizlog.ClientIPHeader, "192.0.2.10")
		req.Header.Set("User-Agent", "test-client/1.0")
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusNoContent || rec.Header().Get(gizlog.APIKeyNameHeader) != key.Key.Name || rec.Header().Get(gizlog.AuthenticatedPeerHeader) != owner.Public.String() {
			t.Fatalf("response identity: %v", rec.Header())
		}
		attrs := lifecycleRecordAttrs(capture.records[len(capture.records)-1])
		if attrs["client_ip"] != "192.0.2.10" || attrs["user_agent"] != "test-client/1.0" || attrs["request_path"] != "/" {
			t.Fatalf("lost access metadata: %v", attrs)
		}
		if attrs["api_key_name"] != key.Key.Name || attrs["peer_public_key"] != owner.Public.String() || attrs["request_id"] != rec.Header().Get(requestIDHeader) {
			t.Fatalf("completion: %v", attrs)
		}
		if strings.Contains(fmt.Sprint(attrs), key.Secret) {
			t.Fatal("credential leaked")
		}
	}
}

func TestCanceledHTTPRequestsDoNotReport500InternalError(t *testing.T) {
	t.Run("api key owner lookup canceled", func(t *testing.T) {
		status, code := apiKeyOwnerHTTPError(fmt.Errorf("wrapped: %w", context.Canceled))
		if status != 499 || code != "REQUEST_CANCELED" {
			t.Fatalf("apiKeyOwnerHTTPError(canceled) = (%d, %q), want (499, REQUEST_CANCELED)", status, code)
		}
	})

	t.Run("fiber handler 500 on canceled context becomes 499", func(t *testing.T) {
		capture := captureSlog(t)
		app := fiber.New(fiber.Config{DisableStartupMessage: true})
		app.Use(observeFiberRoute)
		app.Get("/device", func(ctx *fiber.Ctx) error {
			ctx.Set(gizlog.AuthenticatedPeerHeader, "peer-key-1")
			ctx.Set(gizlog.APIKeyNameHeader, "key-1")
			return ctx.Status(http.StatusInternalServerError).JSON(map[string]any{
				"error": map[string]any{"code": "INTERNAL_ERROR", "message": "Internal Server Error"},
			})
		}).Name("GetDevice")
		handler := observeHTTPHandler(fiberHTTPHandler(app), httpObservationOptions{surface: observability.SurfacePeerHTTP})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/device", nil).WithContext(ctx))

		if rec.Code != 499 {
			t.Fatalf("status = %d, want 499", rec.Code)
		}
		if rec.Header().Get(gizlog.AuthenticatedPeerHeader) != "peer-key-1" || rec.Header().Get(gizlog.APIKeyNameHeader) != "key-1" {
			t.Fatalf("lost edge identity headers on 499 rewrite: %v", rec.Header())
		}
		record, attrs := onlyCapturedRecord(t, capture)
		if record.Level != slog.LevelWarn || attrs["result"] != "canceled" || attrs["status"] != int64(499) || attrs["status_class"] != "4xx" || attrs["error_code"] != "REQUEST_CANCELED" {
			t.Fatalf("record = (%v, %#v)", record.Level, attrs)
		}
	})

	t.Run("fiber panic stays 500 even on canceled context", func(t *testing.T) {
		capture := captureSlog(t)
		app := fiber.New(fiber.Config{DisableStartupMessage: true})
		app.Get("/panic", func(*fiber.Ctx) error {
			panic("boom")
		})
		handler := observeHTTPHandler(fiberHTTPHandler(app), httpObservationOptions{surface: observability.SurfacePeerHTTP})
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		rec := httptest.NewRecorder()
		handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/panic", nil).WithContext(ctx))

		if rec.Code != http.StatusInternalServerError {
			t.Fatalf("status = %d, want 500", rec.Code)
		}
		record, attrs := onlyCapturedRecord(t, capture)
		if record.Level != slog.LevelError || attrs["result"] != "panic" || attrs["status"] != int64(http.StatusInternalServerError) {
			t.Fatalf("record = (%v, %#v)", record.Level, attrs)
		}
	})
}
