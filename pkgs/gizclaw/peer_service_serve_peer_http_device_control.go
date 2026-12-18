package gizclaw

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"regexp"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/peerhttp"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcapi"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/internal/observability"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/peertelemetry"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/GizClaw/gizclaw-go/pkgs/internal/keyedlock"
)

const (
	deviceControlTimeout    = 5 * time.Second
	deviceRestartGrace      = time.Minute
	deviceUpdateIdleTimeout = 5 * time.Minute
	deviceWifiScanTimeout   = 8 * time.Second
	minWifiScanTimeout      = time.Second
	maxWifiScanTimeout      = 15 * time.Second
	maxDeviceSoundBytes     = 32
	maxDeviceSSIDBytes      = 32
	minWifiPassphraseBytes  = 8
	maxWifiPassphraseBytes  = 63

	// Bounds a device may not exceed in a wifi.scan tool answer. They match
	// api/proto/rpc/nanopb.options, which only constrains the C SDK; a device
	// built on any other SDK can answer with more, so the Server enforces them
	// again before the values reach the Public HTTP contract.
	maxWifiScanResults    = 32
	maxWifiScanBSSIDBytes = 17
	maxWifiSecurityBytes  = 5

	deviceOfflineCode         = "DEVICE_OFFLINE"
	deviceTimeoutCode         = "DEVICE_TIMEOUT"
	deviceRejectedCode        = "DEVICE_REJECTED"
	deviceUnsupportedCode     = "DEVICE_UNSUPPORTED"
	deviceErrorCode           = "DEVICE_ERROR"
	wifiNetworkNotFoundKey    = "WIFI_NETWORK_NOT_FOUND"
	deviceResourceNotFoundKey = "DEVICE_RESOURCE_NOT_FOUND"
)

// deviceController forwards Public HTTP control commands to the API key
// owner's active device connection through MHS and predefined tool RPCs.
//
// Commands for one owner are serialized in arrival order and never merged or
// replayed. After a device acknowledges a reboot, later commands answer
// DEVICE_OFFLINE until a different connection replaces the acknowledged one.
type deviceController struct {
	manager *Manager
	status  peertelemetry.PeerStatusStore
	timeout time.Duration
	now     func() time.Time

	locks keyedlock.Locker[giznet.PublicKey]

	mu            sync.Mutex
	transitioning map[giznet.PublicKey]deviceControlTransition
}

type deviceControlTransition struct {
	conn             giznet.Conn
	reason           observability.DeviceControlFailureReason
	startedAt        time.Time
	rebootDelayMs    int64
	firmwareUpdate   bool
	previousUpdateID string
}

func newDeviceController(manager *Manager, status peertelemetry.PeerStatusStore) *deviceController {
	return &deviceController{manager: manager, status: status, timeout: deviceControlTimeout, now: time.Now}
}

// deviceControlError is the redacted HTTP projection of one control failure.
type deviceControlError struct {
	Status  int
	Code    string
	Message string
}

func (e *deviceControlError) response() apitypes.ErrorResponse {
	return apiError(e.Code, e.Message)
}

func deviceOfflineError() *deviceControlError {
	return &deviceControlError{Status: http.StatusConflict, Code: deviceOfflineCode, Message: "device is offline"}
}

func (c *deviceController) controlTimeout() time.Duration {
	if c == nil || c.timeout <= 0 {
		return deviceControlTimeout
	}
	return c.timeout
}

func (c *deviceController) clock() time.Time {
	if c == nil || c.now == nil {
		return time.Now()
	}
	return c.now()
}

// The owner command lock serializes checks and changes for a single owner.
// c.mu protects only map access, never storage, transport or manager calls.
func (c *deviceController) transitionPending(ctx context.Context, owner giznet.PublicKey) observability.DeviceControlFailureReason {
	c.mu.Lock()
	tr, ok := c.transitioning[owner]
	c.mu.Unlock()
	if !ok {
		return ""
	}
	current, active := c.manager.Peer(owner)
	if !active || current != tr.conn {
		c.setTransition(owner, deviceControlTransition{})
		return ""
	}
	if tr.reason != observability.ControlFailureRestartTransition {
		return tr.reason
	}

	if tr.firmwareUpdate {
		// An accepted update may fail without ever rebooting. A previous
		// attempt or a late packet must not release a newer update.
		lastActivity := tr.startedAt
		if c.status != nil {
			readCtx, cancel := context.WithTimeout(ctx, c.controlTimeout())
			status, err := c.status.GetStatus(readCtx, owner)
			cancel()
			if err != nil {
				return tr.reason
			}
			ota := status.Ota
			if ota != nil && ota.UpdateId != tr.previousUpdateID &&
				!ota.ObservedAt.Before(tr.startedAt) && !ota.ObservedAt.After(c.clock()) {
				if ota.State == "failed" {
					c.setTransition(owner, deviceControlTransition{})
					return ""
				}
				lastActivity = ota.ObservedAt
			}
		}
		if c.clock().Sub(lastActivity) < deviceUpdateIdleTimeout {
			return tr.reason
		}
	} else {
		// Avoid overflowing time.Duration for a large int64 delay_ms.
		elapsed := c.clock().Sub(tr.startedAt)
		if elapsed < deviceRestartGrace || (elapsed-deviceRestartGrace).Milliseconds() < tr.rebootDelayMs {
			return tr.reason
		}
	}

	// The expected disconnect never arrived. Retire only the connection
	// that acknowledged the command. Never replay it or forward this request
	// to a device that may still be resetting.
	c.manager.SetPeerDown(owner, tr.conn)
	_ = tr.conn.Close()
	c.setTransition(owner, deviceControlTransition{})
	return tr.reason
}

func (c *deviceController) setTransition(owner giznet.PublicKey, tr deviceControlTransition) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if tr.conn == nil {
		delete(c.transitioning, owner)
		return
	}
	if c.transitioning == nil {
		c.transitioning = make(map[giznet.PublicKey]deviceControlTransition)
	}
	c.transitioning[owner] = tr
}

// deviceControlOptions tunes one forwarded control command.
type deviceControlOptions struct {
	authorize func(context.Context) *deviceControlError
	// Optional read on the same Peer under the owner lock and command
	// deadline. Reauthorize the mutation after the read completes.
	prepare    func(context.Context, *rpcClient, net.Conn) error
	transition deviceControlTransition
	timeout    time.Duration
	// notFoundCode is the Public HTTP error code for a NOT_FOUND answer from
	// this route. Routes that name a specific resource set it; the rest fall
	// back to the generic code rather than borrowing another route's.
	notFoundCode string
}

// callDeviceControl serializes one control operation for owner and maps transport,
// timeout, and device RPC errors onto the Public HTTP error contract. after
// runs on success while the owner command lock is still held, so response
// write-back cannot interleave with a later command for the same owner.
func callDeviceControl[T any](ctx context.Context, c *deviceController, owner giznet.PublicKey, opts deviceControlOptions, call func(context.Context, *rpcClient, net.Conn) (*T, error), after func(context.Context, *T) error) (*T, *deviceControlError) {
	if c == nil || c.manager == nil {
		return nil, &deviceControlError{Status: http.StatusInternalServerError, Code: publicHTTPInternalErrorCode, Message: http.StatusText(http.StatusInternalServerError)}
	}
	release, err := c.locks.Acquire(ctx, owner)
	if err != nil {
		return nil, &deviceControlError{Status: http.StatusInternalServerError, Code: publicHTTPInternalErrorCode, Message: http.StatusText(http.StatusInternalServerError)}
	}
	defer release()
	if reason := c.transitionPending(ctx, owner); reason != "" {
		annotateControlFailure(ctx, reason)
		return nil, deviceOfflineError()
	}
	// Resolve the active connection once and dial the RPC stream on that
	// same connection, so the reboot marker always names the connection that
	// actually answered even if the device reconnects mid-command.
	target, ok := c.manager.Peer(owner)
	if !ok || target == nil {
		annotateControlFailure(ctx, observability.ControlFailurePeerMissing)
		return nil, deviceOfflineError()
	}
	timeout := opts.timeout
	if timeout <= 0 {
		timeout = c.controlTimeout()
	}
	callCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	open := func() (net.Conn, *deviceControlError) {
		stream, err := target.Dial(ServicePeerRPC)
		if err != nil {
			failure := mapDeviceControlError(fmt.Errorf("dial peer rpc: %w", err), callCtx, opts.notFoundCode)
			annotateControlFailure(ctx, observability.ControlFailureRPCDial)
			return nil, failure
		}
		if opts.authorize != nil {
			if failure := opts.authorize(callCtx); failure != nil {
				_ = stream.Close()
				return nil, failure
			}
		}
		return stream, nil
	}
	if opts.prepare != nil {
		read, failure := open()
		if failure != nil {
			return nil, failure
		}
		err = opts.prepare(callCtx, &rpcClient{}, read)
		_ = read.Close()
		if err != nil {
			return nil, mapDeviceControlError(err, callCtx, opts.notFoundCode)
		}
	}
	stream, failure := open()
	if failure != nil {
		return nil, failure
	}
	defer func() { _ = stream.Close() }()
	tr := opts.transition
	if tr.firmwareUpdate && c.status != nil {
		status, err := c.status.GetStatus(callCtx, owner)
		if err != nil {
			return nil, internalDeviceControlError()
		}
		if status.Ota != nil {
			tr.previousUpdateID = status.Ota.UpdateId
		}
	}
	if tr.firmwareUpdate {
		// The first observation can race the acknowledgement. Telemetry
		// timestamps have millisecond precision.
		tr.startedAt = c.clock().Truncate(time.Millisecond)
	}
	result, err := call(callCtx, &rpcClient{}, stream)
	if err != nil {
		return nil, mapDeviceControlError(err, callCtx, opts.notFoundCode)
	}
	if tr.reason != "" {
		tr.conn = target
		if !tr.firmwareUpdate {
			tr.startedAt = c.clock()
		}
		c.setTransition(owner, tr)
	}
	if after != nil {
		if err := after(ctx, result); err != nil {
			return nil, &deviceControlError{Status: http.StatusInternalServerError, Code: publicHTTPInternalErrorCode, Message: http.StatusText(http.StatusInternalServerError)}
		}
	}
	return result, nil
}

func annotateControlFailure(ctx context.Context, reason observability.DeviceControlFailureReason) {
	observability.Annotate(ctx, observability.AnnotationDeviceControlFailure, string(reason))
}

// mapDeviceControlError projects one control failure onto the Public HTTP
// error contract. The HTTP status comes from the canonical status code table,
// so a code this function does not name specifically still reaches the client
// as itself instead of a bad gateway. notFoundCode names the resource a
// NOT_FOUND answer refers to on the calling route.
func mapDeviceControlError(err error, ctx context.Context, notFoundCode string) *deviceControlError {
	switch {
	case errors.Is(err, ErrDeviceOffline), isPeerDisconnectedError(err):
		annotateControlFailure(ctx, observability.ControlFailureRPCDisconnected)
		return deviceOfflineError()
	}
	if rpcErr, ok := errors.AsType[rpcapi.Error](err); ok {
		switch rpcErr.Code {
		case rpcapi.StatusCodeInvalidArgument, rpcapi.StatusCodeOutOfRange:
			return &deviceControlError{Status: http.StatusBadRequest, Code: deviceRejectedCode, Message: "device rejected the request parameters"}
		case rpcapi.StatusCodeUnimplemented:
			return &deviceControlError{Status: http.StatusNotImplemented, Code: deviceUnsupportedCode, Message: "device does not support this command"}
		case rpcapi.StatusCodeNotFound:
			code := notFoundCode
			if code == "" {
				code = deviceResourceNotFoundKey
			}
			return &deviceControlError{Status: http.StatusNotFound, Code: code, Message: "device has no matching resource"}
		case rpcapi.StatusCodeDeadlineExceeded:
			annotateControlFailure(ctx, observability.ControlFailureRPCTimeout)
			return &deviceControlError{Status: http.StatusGatewayTimeout, Code: deviceTimeoutCode, Message: "device did not respond in time"}
		case rpcapi.StatusCodeUnavailable:
			annotateControlFailure(ctx, observability.ControlFailureRPCUnavailable)
			return deviceOfflineError()
		default:
			// A code with no projection stays a bad gateway: the fault is the
			// device's, and its own permission or state model is not the
			// Public HTTP contract's. Redacting it also keeps device detail
			// out of the response.
			return &deviceControlError{Status: http.StatusBadGateway, Code: deviceErrorCode, Message: "device returned an error"}
		}
	}
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(ctx.Err(), context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		annotateControlFailure(ctx, observability.ControlFailureRPCTimeout)
		return &deviceControlError{Status: http.StatusGatewayTimeout, Code: deviceTimeoutCode, Message: "device did not respond in time"}
	}
	return &deviceControlError{Status: http.StatusBadGateway, Code: deviceErrorCode, Message: "device returned an error"}
}

// applyReportedStatus stores the PeerStatus the device reported in a control
// response under the same per-owner lock as telemetry status sync.
func (c *deviceController) applyReportedStatus(ctx context.Context, owner giznet.PublicKey, reported rpcapi.PeerStatus) (apitypes.PeerStatus, error) {
	status, err := convertRPCType[apitypes.PeerStatus](reported)
	if err != nil {
		return apitypes.PeerStatus{}, err
	}
	if c.status == nil {
		return status, nil
	}
	mu := c.manager.telemetryStatusLock(owner)
	if mu != nil {
		mu.Lock()
		defer mu.Unlock()
	}
	return peertelemetry.StatusSync{Store: c.status}.ApplyDeviceStatus(ctx, owner, status, c.clock())
}

// firmwareSha256Pattern mirrors the sha256 pattern of the Public HTTP schema so
// a malformed digest fails before it reaches the device.
var firmwareSha256Pattern = regexp.MustCompile(`^[0-9a-f]{64}$`)

func validateDeviceString(field, value string, maxBytes int) *deviceControlError {
	if value == "" || len(value) > maxBytes || !utf8.ValidString(value) {
		return &deviceControlError{Status: http.StatusBadRequest, Code: publicHTTPInvalidRequestCode, Message: field + " must be non-empty valid UTF-8 of at most 32 bytes"}
	}
	return nil
}

func wifiScanTimeout(milliseconds int64) time.Duration {
	milliseconds = min(max(milliseconds, minWifiScanTimeout.Milliseconds()), maxWifiScanTimeout.Milliseconds())
	return time.Duration(milliseconds) * time.Millisecond
}

// wifiScanResults projects an untrusted device answer onto the Public HTTP
// contract, rejecting the whole answer when it exceeds the declared bounds.
//
// The device is the sole source of these values and only the C SDK is bounded
// by nanopb, so an unbounded answer would otherwise be reflected verbatim to
// the API key holder. The failure is reported as a plain device error and
// never quotes the offending value.
func wifiScanResults(results []rpcapi.WifiScanResult) ([]peerhttp.DeviceWifiScanResult, *deviceControlError) {
	if len(results) > maxWifiScanResults {
		return nil, invalidDeviceScanError()
	}
	networks := make([]peerhttp.DeviceWifiScanResult, len(results))
	for i := range results {
		network := results[i]
		if !validDeviceScanString(&network.Ssid, maxDeviceSSIDBytes, true) ||
			!validDeviceScanString(network.Bssid, maxWifiScanBSSIDBytes, false) ||
			!validDeviceScanString(network.Security, maxWifiSecurityBytes, false) {
			return nil, invalidDeviceScanError()
		}
		networks[i] = peerhttp.DeviceWifiScanResult{
			Ssid: network.Ssid, Bssid: network.Bssid, RssiDbm: network.RssiDbm,
			FrequencyMhz: network.FrequencyMhz, Security: network.Security,
		}
	}
	return networks, nil
}

// validDeviceScanString reports whether an optional device-provided string
// fits the contract. An absent value is valid unless the field is required.
func validDeviceScanString(value *string, maxBytes int, required bool) bool {
	if value == nil {
		return !required
	}
	if required && *value == "" {
		return false
	}
	return len(*value) <= maxBytes && utf8.ValidString(*value)
}

func invalidDeviceScanError() *deviceControlError {
	return &deviceControlError{Status: http.StatusBadGateway, Code: deviceErrorCode, Message: "device returned an invalid scan result"}
}
