package gizclaw

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcapi"
	rpcpb "github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcproto"
)

type transitionDevice struct {
	*fakeDeviceConn
	closed bool
}

func (d *transitionDevice) Close() error {
	d.closed = true
	return nil
}

func newTransitionDevice() *transitionDevice {
	return &transitionDevice{fakeDeviceConn: newFakeToolConn(func(_ context.Context, tool rpcpb.ClientTool, req *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
		switch tool {
		case rpcpb.ClientTool_CLIENT_TOOL_DEVICE_REBOOT:
			return newRPCResultResponse(req.Id, rpcapi.ClientDeviceRebootResponse{}, (*rpcapi.RPCPayload).FromClientDeviceRebootResponse)
		case rpcpb.ClientTool_CLIENT_TOOL_DEVICE_FACTORY_RESET:
			return newRPCResultResponse(req.Id, rpcapi.ClientDeviceFactoryResetResponse{}, (*rpcapi.RPCPayload).FromClientDeviceFactoryResetResponse)
		case rpcpb.ClientTool_CLIENT_TOOL_FIRMWARE_UPDATE:
			return newRPCResultResponse(req.Id, rpcapi.ClientFirmwareUpdateResponse{}, (*rpcapi.RPCPayload).FromClientFirmwareUpdateResponse)
		case rpcpb.ClientTool_CLIENT_TOOL_AUDIOPLAYER_GET:
			status := &rpcpb.AudioPlayerStatus{State: "stopped", Repeat: "off"}
			return newRPCResultResponse(req.Id, &rpcpb.ClientDeviceAudioPlayerGetResponse{Value: status}, (*rpcapi.RPCPayload).FromClientDeviceAudioPlayerGetResponse)
		case rpcpb.ClientTool_CLIENT_TOOL_AUDIOPLAYER_PLAY:
			status := &rpcpb.AudioPlayerStatus{State: "buffering", Repeat: "off", PlaylistLength: 1, CurrentIndex: new(uint32)}
			return newRPCResultResponse(req.Id, &rpcpb.ClientDeviceAudioPlayerPlayResponse{Value: status}, (*rpcapi.RPCPayload).FromClientDeviceAudioPlayerPlayResponse)
		}
		return rpcapi.Error{RequestID: req.Id, Code: rpcapi.StatusCodeUnimplemented}.RPCResponse(), nil
	})}
}

func TestFirmwareFailureRestoresPlayerControl(t *testing.T) {
	f := newDeviceHTTPFixture(t)
	dev := newTransitionDevice()
	f.manager.SetPeerUp(f.owner, dev)
	now := time.Now().Truncate(time.Millisecond).UTC()
	f.control.now = func() time.Time { return now }
	report := func(id, state string, at time.Time) {
		t.Helper()
		err := f.manager.PeerRun.PutOTAStatus(t.Context(), f.owner, apitypes.PeerOtaStatus{UpdateId: id, State: state, ObservedAt: at})
		if err != nil {
			t.Fatal(err)
		}
	}
	report("previous", "failed", now.Add(-time.Second))
	if resp := f.invoke(t, "firmware.update", "{}"); resp.Code != http.StatusOK {
		t.Fatal(resp.Body.String())
	}
	blocked := func() {
		t.Helper()
		resp := f.invoke(t, "audioplayer.get", "{}")
		if resp.Code != http.StatusConflict || errorCode(t, resp) != deviceOfflineCode || dev.closed || dev.calls.Load() != 1 {
			t.Fatalf("expected blocked player call on live connection, status=%d closed=%v calls=%d", resp.Code, dev.closed, dev.calls.Load())
		}
	}
	blocked()
	report("delayed", "failed", now.Add(-time.Millisecond))
	blocked()
	now = now.Add(4 * time.Minute)
	report("current", "started", now)
	now = now.Add(2 * time.Minute)
	blocked()
	report("current", "failed", now)
	if resp := f.invoke(t, "audioplayer.get", "{}"); resp.Code != http.StatusOK || dev.closed || dev.calls.Load() != 2 {
		t.Fatalf("player unavailable after failed update: %d %s closed=%v calls=%d", resp.Code, resp.Body, dev.closed, dev.calls.Load())
	}
}

func TestFirmwareTransitionGuardsResumeReadAndReauthorizesPlay(t *testing.T) {
	f := newDeviceHTTPFixture(t)
	dev := newTransitionDevice()
	f.manager.SetPeerUp(f.owner, dev)
	now := time.Now().UTC().Truncate(time.Millisecond)
	f.control.now = func() time.Time { return now }
	if resp := f.invoke(t, "firmware.update", "{}"); resp.Code != http.StatusOK {
		t.Fatal(resp.Body.String())
	}

	checks := 0
	authorize := func(context.Context) *deviceControlError {
		checks++
		if checks == 2 {
			return &deviceControlError{Status: http.StatusForbidden}
		}
		return nil
	}
	resume := func() *deviceControlError {
		_, failure := f.public.invokeClientToolForOwner(t.Context(), f.owner, "audioplayer.play", map[string]any{}, authorize, true)
		return failure
	}
	if failure := resume(); failure == nil || failure.Code != deviceOfflineCode || checks != 0 || dev.calls.Load() != 1 {
		t.Fatalf("pending update allowed a resume read: failure=%v checks=%d calls=%d", failure, checks, dev.calls.Load())
	}
	if err := f.manager.PeerRun.PutOTAStatus(t.Context(), f.owner, apitypes.PeerOtaStatus{UpdateId: "current", State: "failed", ObservedAt: now}); err != nil {
		t.Fatal(err)
	}
	// After recovery, revoking access between the status read and play must
	// prevent the mutation. Only the firmware and read RPCs have run.
	if failure := resume(); failure == nil || failure.Status != http.StatusForbidden || checks != 2 || dev.calls.Load() != 2 {
		t.Fatalf("revoked resume: failure=%v checks=%d calls=%d", failure, checks, dev.calls.Load())
	}
	if failure := resume(); failure != nil || checks != 4 || dev.calls.Load() != 4 || dev.closed {
		t.Fatalf("authorized resume: failure=%v checks=%d calls=%d closed=%v", failure, checks, dev.calls.Load(), dev.closed)
	}
}

func TestStalledRestartRequiresNewConnection(t *testing.T) {
	for _, tc := range []struct {
		tool, args string
		wait       time.Duration
	}{
		{"device.reboot", `{"delay_ms":45000}`, 105 * time.Second},
		{"device.factory_reset", "{}", time.Minute},
		{"firmware.update", "{}", 5 * time.Minute},
	} {
		t.Run(tc.tool, func(t *testing.T) {
			f := newDeviceHTTPFixture(t)
			dev := newTransitionDevice()
			f.manager.SetPeerUp(f.owner, dev)
			now := time.Now().Truncate(time.Millisecond)
			f.control.now = func() time.Time { return now }
			if resp := f.invoke(t, tc.tool, tc.args); resp.Code != http.StatusOK {
				t.Fatal(resp.Body.String())
			}
			now = now.Add(tc.wait - time.Millisecond)
			if resp := f.invoke(t, "audioplayer.get", "{}"); resp.Code != http.StatusConflict || dev.closed {
				t.Fatalf("premature recovery: %d closed=%v", resp.Code, dev.closed)
			}
			now = now.Add(time.Millisecond)
			if resp := f.invoke(t, "audioplayer.get", "{}"); resp.Code != http.StatusConflict || !dev.closed || dev.calls.Load() != 1 {
				t.Fatalf("stalled connection: %d closed=%v calls=%d", resp.Code, dev.closed, dev.calls.Load())
			}
			if _, online := f.manager.Peer(f.owner); online {
				t.Fatal("stalled connection still online")
			}
			next := newTransitionDevice()
			f.manager.SetPeerUp(f.owner, next)
			if resp := f.invoke(t, "audioplayer.get", "{}"); resp.Code != http.StatusOK || next.closed || next.calls.Load() != 1 {
				t.Fatalf("replacement: %d %s calls=%d", resp.Code, resp.Body, next.calls.Load())
			}
		})
	}
}

func TestFirmwareTransitionIgnoresFutureFailureAndProtectsReplacement(t *testing.T) {
	f := newDeviceHTTPFixture(t)
	dev := newTransitionDevice()
	f.manager.SetPeerUp(f.owner, dev)
	now := time.Now().UTC()
	f.control.now = func() time.Time { return now }
	if resp := f.invoke(t, "firmware.update", "{}"); resp.Code != http.StatusOK {
		t.Fatal(resp.Body.String())
	}
	err := f.manager.PeerRun.PutOTAStatus(t.Context(), f.owner, apitypes.PeerOtaStatus{UpdateId: "future", State: "failed", ObservedAt: now.Add(time.Hour)})
	if err != nil {
		t.Fatal(err)
	}
	if resp := f.invoke(t, "audioplayer.get", "{}"); resp.Code != http.StatusConflict || dev.closed || dev.calls.Load() != 1 {
		t.Fatalf("future report bypassed update guard: %d", resp.Code)
	}
	next := newTransitionDevice()
	f.manager.SetPeerUp(f.owner, next)
	now = now.Add(6 * time.Minute)
	if resp := f.invoke(t, "audioplayer.get", "{}"); resp.Code != http.StatusOK || next.closed || next.calls.Load() != 1 {
		t.Fatalf("fresh connection blocked by old transition: %d %s", resp.Code, resp.Body)
	}
}
