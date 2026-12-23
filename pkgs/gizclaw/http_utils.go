package gizclaw

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net"
	"net/http"
	"path"
	"reflect"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/felixge/httpsnoop"
	"github.com/gofiber/fiber/v2"
	"github.com/valyala/fasthttp"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcapi"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/internal/observability"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/system/apikey"
	"github.com/GizClaw/gizclaw-go/pkgs/gizlog"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet/gizhttp"
	"github.com/GizClaw/gizclaw-go/pkgs/infraflow"
)

func authenticateFiberAPIKey(ctx *fiber.Ctx, server *apikey.Server) (apikey.Principal, bool) {
	if server == nil {
		writeFiberAPIKeyError(ctx, errors.New("API key service is not configured"))
		return apikey.Principal{}, false
	}
	principal, err := server.Authenticate(ctx.UserContext(), bearerCredential(ctx.Get(fiber.HeaderAuthorization)))
	if err != nil {
		writeFiberAPIKeyError(ctx, err)
		return apikey.Principal{}, false
	}
	ctx.SetUserContext(withAPIKeyLogIdentity(ctx.UserContext(), principal))
	if trusted, _ := ctx.UserContext().Value(trustedEdgeHTTPKey{}).(bool); trusted {
		ctx.Set(gizlog.AuthenticatedPeerHeader, principal.Key.Owner)
		ctx.Set(gizlog.APIKeyNameHeader, principal.Key.Name)
	}
	return principal, true
}

func authenticateHTTPAPIKey(w http.ResponseWriter, r *http.Request, server *apikey.Server) (apikey.Principal, bool) {
	if server == nil {
		writeHTTPAPIKeyError(w, errors.New("API key service is not configured"))
		return apikey.Principal{}, false
	}
	principal, err := server.Authenticate(r.Context(), bearerCredential(r.Header.Get("Authorization")))
	if err != nil {
		writeHTTPAPIKeyError(w, err)
		return apikey.Principal{}, false
	}
	*r = *r.WithContext(withAPIKeyLogIdentity(r.Context(), principal))
	if trusted, _ := r.Context().Value(trustedEdgeHTTPKey{}).(bool); trusted {
		w.Header().Set(gizlog.AuthenticatedPeerHeader, principal.Key.Owner)
		w.Header().Set(gizlog.APIKeyNameHeader, principal.Key.Name)
	}
	return principal, true
}

func withAPIKeyLogIdentity(ctx context.Context, principal apikey.Principal) context.Context {
	ctx = apikey.WithPrincipal(ctx, principal)
	ctx = gizlog.WithPeerPublicKey(ctx, principal.Key.Owner)
	ctx = gizlog.WithAPIKeyName(ctx, principal.Key.Name)
	observability.SetPeer(ctx, principal.Key.Owner, "")
	observability.FromContext(ctx).SetAPIKeyName(principal.Key.Name)
	return ctx
}

func bearerCredential(value string) string {
	kind, credential, ok := strings.Cut(strings.TrimSpace(value), " ")
	if !ok || !strings.EqualFold(kind, "Bearer") {
		return ""
	}
	return strings.TrimSpace(credential)
}

func writeFiberAPIKeyError(ctx *fiber.Ctx, _ error) {
	ctx.Status(http.StatusUnauthorized)
	_ = ctx.JSON(apitypes.NewErrorResponse("INVALID_API_KEY", "missing or invalid bearer API key"))
}

func writeHTTPAPIKeyError(w http.ResponseWriter, _ error) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusUnauthorized)
	_ = json.NewEncoder(w).Encode(apitypes.NewErrorResponse("INVALID_API_KEY", "missing or invalid bearer API key"))
}

func setPublicHTTPCORSHeaders(header http.Header, origin string) {
	setHTTPCORSOrigin(header, origin)
	header.Set("Access-Control-Allow-Methods", "GET,POST,PUT,DELETE,OPTIONS")
	header.Set("Access-Control-Allow-Headers", "Authorization,Content-Type,X-Giznet-Nonce,X-Giznet-Public-Key,X-Giznet-Timestamp,X-Request-ID")
	header.Set("Access-Control-Expose-Headers", "Content-Length,Content-Type,X-Request-ID")
}

func setHTTPCORSOrigin(header http.Header, origin string) {
	if origin == "" {
		header.Set("Access-Control-Allow-Origin", "*")
		return
	}
	header.Set("Access-Control-Allow-Origin", origin)
	for _, value := range header.Values("Vary") {
		for token := range strings.SplitSeq(value, ",") {
			if strings.EqualFold(strings.TrimSpace(token), "Origin") || strings.TrimSpace(token) == "*" {
				return
			}
		}
	}
	header.Add("Vary", "Origin")
}

const (
	requestIDHeader          = "X-Request-ID"
	maxObservedResponseBytes = 64 << 10
)

var requestIDRE = regexp.MustCompile(`^[a-f0-9]{32}$`)
var observedErrorCodeRE = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$`)

var requestIDWarningAt atomic.Int64

type trustedEdgeHTTPKey struct{}

type httpObservationOptions struct {
	surface       observability.Surface
	peerPublicKey string
	peerRole      string
	entropy       io.Reader
	trustedEdge   bool
	infraFlows    *infraflow.Counters
}

type httpActivitySample struct {
	observer *infraflow.Observer
	started  time.Time
	bytes    int64
}

func beginHTTPActivity(observer *infraflow.Observer, path string) *httpActivitySample {
	if observer == nil || path == infraflow.Path {
		return nil
	}
	started, selected := observer.Begin()
	if !selected {
		return nil
	}
	return &httpActivitySample{observer: observer, started: started}
}

func observeHTTPHandler(next http.Handler, opts httpObservationOptions) http.Handler {
	if next == nil {
		next = http.NotFoundHandler()
	}
	var activity *infraflow.Observer
	if opts.trustedEdge {
		activity = opts.infraFlows.EdgeObserver(opts.peerPublicKey)
	}
	return http.HandlerFunc(func(writer http.ResponseWriter, request *http.Request) {
		outcome := observability.NewOutcome(observability.TransportHTTP, opts.surface, "unknown")
		outcome.SetPeer(opts.peerPublicKey, opts.peerRole)
		outcome.SetHTTPMetadata(gizlog.HTTPRequestMetadata(request, opts.trustedEdge))
		entropy := opts.entropy
		if entropy == nil {
			entropy = rand.Reader
		}
		forwardedID := ""
		if opts.trustedEdge {
			forwardedID = request.Header.Get(requestIDHeader)
		}
		requestID, requestIDErr := validOrNewRequestID(forwardedID, entropy)
		if requestIDErr != nil {
			warnRequestIDGeneration(request.Context())
			http.Error(writer, "request ID generation failed", http.StatusInternalServerError)
			return
		}
		if requestID != "" {
			request.Header.Set(requestIDHeader, requestID)
			writer.Header().Set(requestIDHeader, requestID)
			outcome.SetRequestID(requestID)
		}
		ctx := gizlog.WithRequestID(request.Context(), requestID)
		ctx = gizlog.WithPeerPublicKey(ctx, opts.peerPublicKey)
		ctx = context.WithValue(ctx, trustedEdgeHTTPKey{}, opts.trustedEdge)
		ctx = observability.WithOutcome(ctx, outcome)
		request = request.WithContext(ctx)

		sample := beginHTTPActivity(activity, request.URL.Path)
		status := http.StatusOK
		wroteHeader := false
		var writeErr error
		body := make([]byte, 0, 1024)
		overflow := false
		captureBody := func(p []byte) {
			if status < http.StatusBadRequest || len(p) == 0 || overflow {
				return
			}
			remaining := maxObservedResponseBytes - len(body)
			if len(p) > remaining {
				overflow = true
				body = nil
				return
			}
			body = append(body, p...)
		}
		wrapped := httpsnoop.Wrap(writer, httpsnoop.Hooks{
			WriteHeader: func(next httpsnoop.WriteHeaderFunc) httpsnoop.WriteHeaderFunc {
				return func(code int) {
					if requestID != "" {
						writer.Header().Set(requestIDHeader, requestID)
					}
					if !wroteHeader {
						status = code
						wroteHeader = true
					}
					next(code)
				}
			},
			Write: func(next httpsnoop.WriteFunc) httpsnoop.WriteFunc {
				return func(p []byte) (int, error) {
					if requestID != "" {
						writer.Header().Set(requestIDHeader, requestID)
					}
					if !wroteHeader {
						wroteHeader = true
					}
					n, err := next(p)
					if sample != nil {
						sample.bytes += int64(n)
					}
					if err != nil && writeErr == nil {
						writeErr = err
					}
					captureBody(p[:n])
					return n, err
				}
			},
			ReadFrom: func(next httpsnoop.ReadFromFunc) httpsnoop.ReadFromFunc {
				return func(source io.Reader) (int64, error) {
					if requestID != "" {
						writer.Header().Set(requestIDHeader, requestID)
					}
					n, err := next(io.TeeReader(source, writerFunc(func(p []byte) (int, error) {
						captureBody(p)
						return len(p), nil
					})))
					if sample != nil {
						sample.bytes += n
					}
					if err != nil && writeErr == nil {
						writeErr = err
					}
					return n, err
				}
			},
		})

		defer func() {
			if requestID != "" && !wroteHeader {
				writer.Header().Set(requestIDHeader, requestID)
			}
			panicValue := recover()
			if panicValue != nil {
				outcome.MarkPanic()
				if !wroteHeader {
					status = 0
				}
			}
			result := httpObservationResult(request.Context(), status)
			if writeErr != nil {
				result = observability.ResultTransportError
			}
			fallbackRoute, fallbackOperation := registeredHTTPFallback(request)
			outcome.SetHTTPFallback(fallbackRoute, fallbackOperation)
			outcome.SetHTTP(request.Method, "", status, result)
			if status >= http.StatusBadRequest {
				outcome.SetErrorCode(observedHTTPErrorCode(writer.Header().Get("Content-Type"), body, overflow, status))
			}
			if sample != nil {
				sample.observer.End(sample.started, sample.bytes)
			}
			observability.Log(request.Context(), outcome)
			if panicValue != nil {
				panic(panicValue)
			}
		}()

		next.ServeHTTP(wrapped, request)
	})
}

func registeredHTTPFallback(request *http.Request) (string, string) {
	if request == nil {
		return "", ""
	}
	pattern := request.Pattern
	if pattern == "" && request.URL != nil {
		switch request.URL.Path {
		case "/server-info", "/webrtc/v1/offer", "/gizclaw/v1/api-keys", "/gizclaw/v1/api-keys/self":
			pattern = request.URL.Path
		default:
			if strings.HasPrefix(request.URL.Path, "/gizclaw/v1/api-keys/") {
				pattern = "/gizclaw/v1/api-keys/{apiKeyName}"
			} else if strings.HasPrefix(request.URL.Path, "/openai/v1/") {
				pattern = "/openai/v1/"
			}
		}
	}
	return pattern, registeredHTTPOperation(request.Method, pattern)
}

func registeredHTTPOperation(method, pattern string) string {
	if pattern == "" {
		return ""
	}
	if method == http.MethodOptions {
		switch pattern {
		case "/server-info", "/webrtc/v1/offer", "/gizclaw/v1/api-keys", "/gizclaw/v1/api-keys/self", "/gizclaw/v1/api-keys/{apiKeyName}", "/openai/v1/":
			return "corsPreflight"
		default:
			return ""
		}
	}
	switch pattern {
	case "/server-info":
		if method == http.MethodGet {
			return "getServerInfo"
		}
	case "/webrtc/v1/offer":
		if method == http.MethodPost {
			return "createGiznetWebRTCOffer"
		}
	case "/gizclaw/v1/api-keys":
		switch method {
		case http.MethodGet:
			return "listAPIKeys"
		case http.MethodPost:
			return "createAPIKey"
		}
	case "/gizclaw/v1/api-keys/self":
		switch method {
		case http.MethodGet:
			return "getSelfAPIKey"
		case http.MethodDelete:
			return "revokeSelfAPIKey"
		}
	case "/gizclaw/v1/api-keys/{apiKeyName}":
		switch method {
		case http.MethodGet:
			return "getAPIKey"
		case http.MethodDelete:
			return "revokeAPIKey"
		}
	case "/openai/v1/":
		return "openAIProxy"
	}
	return ""
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }

func observeFiberRoute(ctx *fiber.Ctx) error {
	middlewareRoute := ctx.Route()
	err := ctx.Next()
	outcome := observability.FromContext(ctx.UserContext())
	if outcome == nil {
		return err
	}
	route := ctx.Route()
	if route == nil || route == middlewareRoute {
		return err
	}
	outcome.SetRoute(route.Path)
	if route.Name != "" {
		outcome.SetOperation(openAPIOperationID(route.Name))
		return err
	}
	if len(route.Handlers) == 0 {
		return err
	}
	fn := runtime.FuncForPC(reflect.ValueOf(route.Handlers[len(route.Handlers)-1]).Pointer())
	if fn == nil {
		return err
	}
	name := fn.Name()
	if dot := strings.LastIndexByte(name, '.'); dot >= 0 {
		name = name[dot+1:]
	}
	name = strings.TrimSuffix(name, "-fm")
	outcome.SetOperation(openAPIOperationID(name))
	return err
}

func openAPIOperationID(name string) string {
	if name == "" || name[0] < 'A' || name[0] > 'Z' {
		return name
	}
	return string(name[0]+('a'-'A')) + name[1:]
}

func validOrNewRequestID(value string, entropy io.Reader) (string, error) {
	if requestIDRE.MatchString(value) {
		return value, nil
	}
	if entropy == nil {
		return "", errors.New("request ID entropy reader is nil")
	}
	var raw [16]byte
	if _, err := io.ReadFull(entropy, raw[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(raw[:]), nil
}

func warnRequestIDGeneration(ctx context.Context) {
	now := time.Now().UnixNano()
	previous := requestIDWarningAt.Load()
	if previous != 0 && time.Duration(now-previous) < time.Minute {
		return
	}
	if !requestIDWarningAt.CompareAndSwap(previous, now) {
		return
	}
	slog.WarnContext(context.WithoutCancel(ctx), "gizclaw: request id generation failed")
}

func observedHTTPErrorCode(contentType string, body []byte, overflow bool, status int) string {
	fallback := "HTTP_SERVER_ERROR"
	if status < http.StatusInternalServerError {
		fallback = "HTTP_CLIENT_ERROR"
	}
	if overflow || len(body) == 0 {
		return fallback
	}
	mediaType, _, err := mime.ParseMediaType(contentType)
	if err != nil || mediaType != "application/json" {
		return fallback
	}
	var response apitypes.ErrorResponse
	if err := json.Unmarshal(body, &response); err != nil || !observedErrorCodeRE.MatchString(response.Error.Code) {
		return fallback
	}
	return response.Error.Code
}

func httpObservationResult(ctx context.Context, status int) observability.Result {
	if ctx.Err() != nil {
		return observability.ResultCanceled
	}
	switch {
	case status >= 200 && status < 400:
		return observability.ResultSuccess
	case status >= 400 && status < 500:
		return observability.ResultClientError
	case status >= 500:
		return observability.ResultServerError
	default:
		return observability.ResultTransportError
	}
}

// fiberHTTPHandler adapts a Fiber app to net/http for gizhttp.NewServer.
func fiberHTTPHandler(app *fiber.App) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		req := fasthttp.AcquireRequest()
		defer fasthttp.ReleaseRequest(req)

		streamUpload := r.Method == http.MethodPost && strings.EqualFold(path.Clean(r.URL.Path), "/gizclaw/v1/device/lua-app/install")
		if r.Body != nil && !streamUpload {
			n, err := io.Copy(req.BodyWriter(), r.Body)
			req.Header.SetContentLength(int(n))
			if err != nil {
				if errors.Is(err, context.Canceled) || errors.Is(r.Context().Err(), context.Canceled) {
					writeHTTPCanceledResponse(w)
					return
				}
				http.Error(w, http.StatusText(http.StatusInternalServerError), http.StatusInternalServerError)
				return
			}
		}
		req.Header.SetMethod(r.Method)
		requestURI := r.URL.RequestURI()
		if requestURI == "" {
			requestURI = r.RequestURI
		}
		req.SetRequestURI(requestURI)
		req.SetHost(r.Host)
		req.Header.SetHost(r.Host)
		for key, values := range r.Header {
			for _, value := range values {
				req.Header.Add(key, value)
			}
		}

		remoteAddr, err := net.ResolveTCPAddr("tcp", r.RemoteAddr)
		if err != nil {
			remoteAddr, _ = net.ResolveTCPAddr("tcp", "127.0.0.1:0")
		}

		var fctx fasthttp.RequestCtx
		fctx.Init(req, remoteAddr, nil)
		var uploadBody io.ReadCloser
		if streamUpload && r.Body != nil {
			uploadBody = gizhttp.InterruptibleRequestBody(w, r.Body)
			fctx.Request.SetBodyStream(uploadBody, -1)
			defer fctx.Request.CloseBodyStream()
		}
		fctx.SetUserValue("__local_user_context__", r.Context())
		panicked := false
		func() {
			defer func() {
				if recovered := recover(); recovered != nil {
					panicked = true
					observability.MarkPanic(r.Context())
					fctx.Response.Reset()
					fctx.Response.SetStatusCode(http.StatusInternalServerError)
					fctx.Response.SetBodyString(http.StatusText(http.StatusInternalServerError))
				}
			}()
			app.Handler()(&fctx)
		}()
		if uploadBody != nil {
			_ = uploadBody.Close()
		}

		statusCode := fctx.Response.StatusCode()
		if statusCode == 0 {
			statusCode = http.StatusOK
		}
		if !panicked && statusCode == http.StatusInternalServerError && errors.Is(r.Context().Err(), context.Canceled) {
			if fctx.Response.IsBodyStream() {
				_ = fctx.Response.CloseBodyStream()
			}
			fctx.Response.Header.VisitAll(func(k, v []byte) {
				key := string(k)
				switch strings.ToLower(key) {
				case "content-type", "content-length", "content-encoding", "transfer-encoding":
					return
				}
				w.Header().Add(key, string(v))
			})
			writeHTTPCanceledResponse(w)
			return
		}
		fctx.Response.Header.VisitAll(func(k, v []byte) {
			w.Header().Add(string(k), string(v))
		})
		if fctx.Response.IsBodyStream() {
			w.WriteHeader(statusCode)
			defer fctx.Response.CloseBodyStream()
			writer := io.Writer(w)
			if flusher, ok := w.(http.Flusher); ok {
				writer = flushWriter{w: w, f: flusher}
			}
			_, _ = io.Copy(writer, fctx.Response.BodyStream())
			return
		}
		responseBody := fctx.Response.Body()
		if len(responseBody) > 0 && w.Header().Get("Content-Length") == "" {
			w.Header().Set("Content-Length", strconv.Itoa(len(responseBody)))
		}
		w.WriteHeader(statusCode)
		_, _ = w.Write(responseBody)
	})
}

func writeHTTPCanceledResponse(w http.ResponseWriter) {
	body, err := json.Marshal(apitypes.NewErrorResponse("REQUEST_CANCELED", "request canceled"))
	if err != nil {
		w.WriteHeader(rpcapi.StatusCodeCancelled.HTTPStatus())
		return
	}
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Content-Length", strconv.Itoa(len(body)))
	w.WriteHeader(rpcapi.StatusCodeCancelled.HTTPStatus())
	_, _ = w.Write(body)
}

type flushWriter struct {
	w io.Writer
	f http.Flusher
}

func (w flushWriter) Write(p []byte) (int, error) {
	n, err := w.w.Write(p)
	w.f.Flush()
	return n, err
}
