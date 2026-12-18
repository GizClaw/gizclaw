package gizclaw

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/adminhttp"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcapi"
	rpcpb "github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/rpcproto"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/agenthost"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/toolcatalog"
	"google.golang.org/protobuf/proto"
)

// runtimeQueueContext observes Acquire's wait without sleeps or a production
// hook. Invoke's typed preparation does not inspect Done before that wait.
type runtimeQueueContext struct {
	context.Context
	waiting chan struct{}
	once    sync.Once
}

func TestRuntimeToolPlaybackCanChangeNonzeroIndex(t *testing.T) {
	f := newDeviceHTTPFixture(t)
	profile, err := f.profiles.ResolveOwnerProfile(t.Context(), f.owner.String())
	if err != nil {
		t.Fatal(err)
	}
	binding := apitypes.RuntimeProfileToolBinding{ClientTool: &apitypes.RuntimeProfileClientTool{Name: "audioplayer.play"}, I18n: map[string]apitypes.RuntimeProfileI18nText{"en": {DisplayName: "Play"}, "zh-CN": {DisplayName: "播放"}}}
	profile.Spec.Resources.Tools = &map[string]apitypes.RuntimeProfileToolBinding{"play": binding}
	response, err := f.profiles.PutRuntimeProfile(t.Context(), adminhttp.PutRuntimeProfileRequestObject{Id: profile.Id, Body: &adminhttp.RuntimeProfileUpsert{Id: profile.Id, Spec: profile.Spec}})
	if err != nil {
		t.Fatal(err)
	}
	updated, ok := response.(adminhttp.PutRuntimeProfile200JSONResponse)
	if !ok {
		t.Fatalf("Profile update: %T", response)
	}
	profile = apitypes.RuntimeProfile(updated)
	device := newFakeToolConn(func(_ context.Context, _ rpcpb.ClientTool, request *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
		params, err := request.Params.AsClientDeviceAudioPlayerPlayRequest()
		if err != nil {
			return nil, err
		}
		return newRPCResultResponse(request.Id, &rpcpb.ClientDeviceAudioPlayerPlayResponse{Value: &rpcpb.AudioPlayerStatus{State: "playing", Repeat: "off", PlaylistLength: 3, CurrentIndex: params.Index, PlaylistRevision: 1}}, (*rpcapi.RPCPayload).FromClientDeviceAudioPlayerPlayResponse)
	})
	f.manager.SetPeerUp(f.owner, device)
	source, target, schema, err := toolcatalog.BindingSchema(profile, binding)
	if err != nil {
		t.Fatal(err)
	}
	tool := toolcatalog.Tool{Alias: "play", Binding: binding, Source: source, Target: target, Schema: schema}
	for _, index := range []int{0, 1, 0} {
		_, err := (&runtimeDevices{public: f.public}).Invoke(t.Context(), f.owner.String(), profile, tool, json.RawMessage(fmt.Sprintf(`{"index":%d}`, index)))
		if err != nil {
			t.Fatalf("index %d: %v", index, err)
		}
	}
	if device.calls.Load() != 3 {
		t.Fatalf("device calls %d", device.calls.Load())
	}
}

func (ctx *runtimeQueueContext) Done() <-chan struct{} {
	ctx.once.Do(func() { close(ctx.waiting) })
	return ctx.Context.Done()
}

func h106ChatSpec() apitypes.RuntimeProfileSpec {
	chat := runtimeProfileHTTPBinding("seed-chat", "Chat")
	var names []string
	var devices []apitypes.MhsV0Device
	tools := map[string]apitypes.RuntimeProfileToolBinding{}
	for _, item := range []struct {
		id, read, write, field string
		hwd                    apitypes.MhsV0DeviceHwd
	}{
		{"speaker.main", "volume.get", "volume.set", "volume_percent", "speaker"},
		{"display.main", "screen.get", "screen.brightness", "brightness_percent", "display"},
		{"led.status", "light.get", "light.brightness", "brightness_percent", "led"},
	} {
		devices = append(devices, apitypes.MhsV0Device{Id: item.id, Hwd: item.hwd})
		names = append(names, item.read, item.write)
		tools[item.read] = apitypes.RuntimeProfileToolBinding{I18n: chat.I18n, Mhs: &apitypes.RuntimeProfileMhsTool{Id: item.id, Operation: "read"}}
		tools[item.write] = apitypes.RuntimeProfileToolBinding{I18n: chat.I18n, Mhs: &apitypes.RuntimeProfileMhsTool{Id: item.id, Operation: "write", Fields: &[]string{item.field}}}
	}
	chat.Toolkit = &apitypes.RuntimeProfileToolSelection{ToolNames: &names}
	return apitypes.RuntimeProfileSpec{
		Workflows: apitypes.RuntimeProfileWorkflows{"chat": chat},
		Resources: apitypes.RuntimeProfileResources{Tools: &tools},
		Mhs:       &apitypes.RuntimeProfileMhs{V0: &apitypes.MhsV0Manifest{Devices: devices}},
	}
}

// The old RPC registry reports methods only. Return a different applied
// percentage to check that the caller receives the device's actual value.
func h106ControlRPC(_ context.Context, req *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
	if req.Method == rpcapi.RPCMethodClientRPCMethodsList {
		report := &rpcpb.ClientRpcMethodsListResponse{Methods: []rpcpb.RpcMethod{
			rpcpb.RpcMethod_RPC_METHOD_CLIENT_MHS_V0_READ, rpcpb.RpcMethod_RPC_METHOD_CLIENT_MHS_V0_WRITE,
		}}
		return newRPCResultResponse(req.Id, report, (*rpcapi.RPCPayload).FromClientRpcMethodsListResponse)
	}
	if req.Method != rpcapi.RPCMethodClientMhsV0Write {
		return nil, fmt.Errorf("unexpected method %s", req.Method)
	}
	write, err := req.Params.AsClientMhsV0WriteRequest()
	if err != nil {
		return nil, err
	}
	var request, response proto.Message
	switch {
	case write.Id == "speaker.main" && write.Hwd == rpcpb.ClientHwd_CLIENT_HWD_SPEAKER:
		request = &rpcpb.SpeakerHwdWriteRequest{VolumePercent: new(uint32(50))}
		response = &rpcpb.SpeakerHwdWriteResponse{Applied: &rpcpb.SpeakerHwdReadResponse{VolumePercent: new(uint32(40))}}
	case write.Id == "display.main" && write.Hwd == rpcpb.ClientHwd_CLIENT_HWD_DISPLAY:
		request = &rpcpb.DisplayHwdWriteRequest{BrightnessPercent: new(uint32(50))}
		response = &rpcpb.DisplayHwdWriteResponse{Applied: &rpcpb.DisplayHwdReadResponse{BrightnessPercent: new(uint32(40))}}
	case write.Id == "led.status" && write.Hwd == rpcpb.ClientHwd_CLIENT_HWD_LED:
		request = &rpcpb.LedHwdWriteRequest{BrightnessPercent: new(uint32(50))}
		response = &rpcpb.LedHwdWriteResponse{Applied: &rpcpb.LedHwdReadResponse{BrightnessPercent: new(uint32(40))}}
	default:
		return nil, fmt.Errorf("unexpected write %v", write)
	}
	want, err := proto.Marshal(request)
	if err != nil || !slices.Equal(write.Payload, want) {
		return nil, fmt.Errorf("unexpected payload %x for %v", write.Payload, request)
	}
	payload, err := proto.Marshal(response)
	if err != nil {
		return nil, err
	}
	return newRPCResultResponse(req.Id, &rpcpb.ClientMhsV0WriteResponse{Payload: payload}, (*rpcapi.RPCPayload).FromClientMhsV0WriteResponse)
}

func TestRuntimeToolH106Chat(t *testing.T) {
	for _, tc := range []struct{ profile, release string }{
		{"h106-tiga", "0.12.5-prod.2+tiga-esp-v4-2"},
		{"h106-tiga", "0.13.2-prod.2+tiga-esp-v4-2"},
		{"h106-zero", "0.12.5-prod.2+zero-esp-v3-0"},
		{"h106-zero", "0.13.2-prod.2+zero-esp-v3-0"},
		{"h106-zero", "0.12.5-prod.1+zero-bk-1-0"},
		{"h106-zero", "0.13.2-prod.2+zero-bk-1-0"},
	} {
		t.Run(tc.release, func(t *testing.T) {
			ctx := t.Context()
			f := newDeviceHTTPFixture(t)
			profile := seedRuntimeProfile(t, f, f.owner, tc.profile, h106ChatSpec())
			if _, err := f.manager.PeerRun.PutStatus(ctx, f.owner, apitypes.PeerStatus{FirmwareVersion: &tc.release}); err != nil {
				t.Fatal(err)
			}
			device := newFakeDeviceConn(h106ControlRPC)
			f.manager.SetPeerUp(f.owner, device)
			var policy *apitypes.ToolkitPolicy
			inv := agenthost.ToolkitInvoker{
				Catalog: &toolcatalog.Catalog{Devices: &runtimeDevices{public: f.public}},
				Owner:   func(context.Context) (string, error) { return f.owner.String(), nil },
				Scope: func(context.Context, string) (apitypes.RuntimeProfile, []string, error) {
					names, err := toolcatalog.Selection(profile, "chat", "seed-chat", policy)
					return profile, names, err
				},
			}
			defs, err := inv.ResolveTools(ctx)
			if err != nil {
				t.Fatal(err)
			}
			var aliases []string
			for _, def := range defs {
				aliases = append(aliases, def.Alias)
			}
			want := []string{"light.brightness", "light.get", "screen.brightness", "screen.get", "volume.get", "volume.set"}
			if !slices.Equal(aliases, want) || device.calls.Load() != 1 {
				t.Fatalf("visible tools %v after %d RPCs", aliases, device.calls.Load())
			}
			invoke := func(name, args, expected string) {
				t.Helper()
				got, err := inv.InvokeTool(ctx, name, json.RawMessage(args))
				if err != nil || !strings.Contains(string(got), expected) {
					t.Fatalf("%s(%s) = %s, %v, want %s", name, args, got, err, expected)
				}
			}
			invoke("volume_set", `{"volume_percent":50}`, `"volume_percent":40`)
			invoke("screen_brightness", `{"brightness_percent":50}`, `"brightness_percent":40`)
			invoke("light_brightness", `{"brightness_percent":50}`, `"brightness_percent":40`)
			invoke("volume_set", `{"volume_percent":101}`, "invalid_arguments")
			policy = &apitypes.ToolkitPolicy{ToolNames: &[]string{"volume.get", "volume.set"}}
			invoke("screen_brightness", `{"brightness_percent":50}`, "unavailable")
			if _, err := f.manager.PeerRun.PutStatus(ctx, f.owner, apitypes.PeerStatus{}); err != nil {
				t.Fatal(err)
			}
			invoke("volume_set", `{"volume_percent":50}`, "unavailable")
			// One catalog lookup, three rediscoveries and writes, two rejected
			// calls after rediscovery. The revoked alias never contacts the Peer.
			if got := device.calls.Load(); got != 9 {
				t.Fatalf("unexpected RPC count %d", got)
			}
		})
	}
}

func TestRuntimeToolH106CapabilityLimits(t *testing.T) {
	const release = "0.13.2-prod.2+tiga-esp-v4-2"
	const unknown = "instance_capability_unknown"
	speaker := &rpcpb.MhsV0InstanceCapability{Id: "speaker.main", Hwd: rpcpb.ClientHwd_CLIENT_HWD_SPEAKER}
	display := &rpcpb.MhsV0InstanceCapability{Id: "display.main", Hwd: rpcpb.ClientHwd_CLIENT_HWD_DISPLAY}
	writable := &rpcpb.MhsV0InstanceCapability{Id: "speaker.main", Hwd: speaker.Hwd, WriteFields: []string{"volume_percent"}}
	for _, tc := range []struct {
		name             string
		profile, version string
		instances        []*rpcpb.MhsV0InstanceCapability
		readOnly         bool
		change           func(*apitypes.RuntimeProfileSpec)
		reason           string
	}{
		{name: "unknown release", version: "0.13.20-prod.2+tiga-esp-v4-2", reason: unknown},
		{name: "different build", version: "0.13.2-e2e.2+tiga-esp-v4-2", reason: unknown},
		{name: "wrong board", profile: "h106-zero", reason: unknown},
		{name: "other profile", profile: "other", reason: unknown},
		{name: "no write method", readOnly: true, reason: "method_unsupported"},
		{name: "partial", instances: []*rpcpb.MhsV0InstanceCapability{display}, reason: unknown},
		{name: "native read only", instances: []*rpcpb.MhsV0InstanceCapability{speaker}, reason: "write_field_unsupported"},
		{name: "duplicate", instances: []*rpcpb.MhsV0InstanceCapability{speaker, writable}, reason: "invalid_device_capabilities"},
		{name: "native write", version: "newer", instances: []*rpcpb.MhsV0InstanceCapability{writable}},
		{name: "other field", change: func(s *apitypes.RuntimeProfileSpec) {
			(*s.Resources.Tools)["volume.set"].Mhs.Fields = &[]string{"volume_percent", "muted"}
		}, reason: "write_field_unsupported"},
		{name: "different instance", change: func(s *apitypes.RuntimeProfileSpec) {
			s.Mhs.V0.Devices[0].Id = "speaker.other"
			(*s.Resources.Tools)["volume.set"].Mhs.Id = "speaker.other"
		}, reason: unknown},
		{name: "retargeted alias", change: func(s *apitypes.RuntimeProfileSpec) {
			(*s.Resources.Tools)["volume.set"] = (*s.Resources.Tools)["screen.brightness"]
		}, reason: unknown},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newDeviceHTTPFixture(t)
			if tc.profile == "" {
				tc.profile = "h106-tiga"
			}
			if tc.version == "" {
				tc.version = release
			}
			if _, err := f.manager.PeerRun.PutStatus(ctx, f.owner, apitypes.PeerStatus{FirmwareVersion: &tc.version}); err != nil {
				t.Fatal(err)
			}
			report := &rpcpb.ClientRpcMethodsListResponse{Methods: []rpcpb.RpcMethod{rpcpb.RpcMethod_RPC_METHOD_CLIENT_MHS_V0_READ}, MhsV0: tc.instances}
			if !tc.readOnly {
				report.Methods = append(report.Methods, rpcpb.RpcMethod_RPC_METHOD_CLIENT_MHS_V0_WRITE)
			}
			f.manager.SetPeerUp(f.owner, newFakeDeviceConn(func(_ context.Context, req *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
				return newRPCResultResponse(req.Id, report, (*rpcapi.RPCPayload).FromClientRpcMethodsListResponse)
			}))
			profile := apitypes.RuntimeProfile{Id: tc.profile, Spec: h106ChatSpec()}
			if tc.change != nil {
				tc.change(&profile.Spec)
			}
			catalog := toolcatalog.Catalog{Devices: &runtimeDevices{public: f.public}}
			got, err := catalog.Resolve(ctx, f.owner.String(), profile, &[]string{"volume.set"})
			if err != nil || len(got) != 1 || got[0].Available != (tc.reason == "") || got[0].Reason != tc.reason {
				t.Fatalf("resolution = %+v, %v, want reason %q", got, err, tc.reason)
			}
		})
	}
}

func TestRuntimeToolH106Resume(t *testing.T) {
	const tiga = "0.12.5-prod.2+tiga-esp-v4-2"
	const zero = "0.13.2-prod.2+zero-bk-1-0"
	for _, tc := range []struct {
		name, product, release, args string
		current                      *uint32
		state, restriction           string
		wantReads                    int32
		wantIndex                    *uint32
		wantError                    bool
	}{
		{name: "resume Tiga", product: "h106-tiga", release: tiga, current: new(uint32(1)), wantReads: 1, wantIndex: new(uint32(1))},
		{name: "resume Zero", product: "h106-zero", release: zero, current: new(uint32(2)), wantReads: 1, wantIndex: new(uint32(2))},
		{name: "explicit zero", product: "h106-tiga", release: tiga, args: `{"index":0}`, current: new(uint32(2)), wantIndex: new(uint32(0))},
		{name: "explicit next", product: "h106-zero", release: zero, args: `{"index":2}`, current: new(uint32(1)), wantIndex: new(uint32(2))},
		{name: "fresh queue", product: "h106-tiga", release: tiga, wantReads: 1},
		{name: "ended", product: "h106-tiga", release: tiga, current: new(uint32(2)), state: "ended", wantReads: 1},
		{name: "unknown firmware", product: "h106-tiga", release: "0.14.0", current: new(uint32(1))},
		{name: "other product", product: "h106-zero", release: tiga, current: new(uint32(1))},
		{name: "no read permission", product: "h106-tiga", release: tiga, restriction: "narrow", wantError: true},
		{name: "explicit with no read permission", product: "h106-tiga", release: tiga, restriction: "narrow", args: `{"index":1}`, wantIndex: new(uint32(1))},
		{name: "wrong read binding", product: "h106-tiga", release: tiga, restriction: "rebind", wantError: true},
		{name: "read revoked during RPC", product: "h106-tiga", release: tiga, current: new(uint32(1)), restriction: "revoke", wantReads: 1, wantError: true},
		{name: "device read failed", product: "h106-tiga", release: tiga, restriction: "error", wantReads: 1, wantError: true},
		{name: "invalid selection", product: "h106-zero", release: zero, current: new(uint32(3)), wantReads: 1, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			f := newDeviceHTTPFixture(t)
			chat := runtimeProfileHTTPBinding("seed-chat", "Chat")
			all := []string{"music.play", "music.status"}
			chat.Toolkit = &apitypes.RuntimeProfileToolSelection{ToolNames: &all}
			read := "audioplayer.get"
			if tc.restriction == "rebind" {
				read = "audioplayer.playlist.get"
			}
			spec := apitypes.RuntimeProfileSpec{
				Workflows: apitypes.RuntimeProfileWorkflows{"chat": chat},
				Resources: apitypes.RuntimeProfileResources{Tools: &map[string]apitypes.RuntimeProfileToolBinding{
					"music.play":   {I18n: chat.I18n, ClientTool: &apitypes.RuntimeProfileClientTool{Name: "audioplayer.play"}},
					"music.status": {I18n: chat.I18n, ClientTool: &apitypes.RuntimeProfileClientTool{Name: read}},
				}},
			}
			profile := seedRuntimeProfile(t, f, f.owner, tc.product, spec)
			if _, err := f.manager.PeerRun.PutStatus(ctx, f.owner, apitypes.PeerStatus{FirmwareVersion: &tc.release}); err != nil {
				t.Fatal(err)
			}
			var reads, plays atomic.Int32
			device := newFakeToolConn(func(_ context.Context, tool rpcpb.ClientTool, req *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
				switch tool {
				case rpcpb.ClientTool_CLIENT_TOOL_AUDIOPLAYER_GET:
					reads.Add(1)
					if tc.restriction == "error" {
						return rpcapi.Error{RequestID: req.Id, Code: rpcapi.StatusCodeUnimplemented}.RPCResponse(), nil
					}
					state := tc.state
					if state == "" {
						state = "stopped"
					}
					status := &rpcpb.AudioPlayerStatus{State: state, Repeat: "off", PlaylistLength: 3, CurrentIndex: tc.current, PlaylistRevision: 7}
					return newRPCResultResponse(req.Id, &rpcpb.ClientDeviceAudioPlayerGetResponse{Value: status}, (*rpcapi.RPCPayload).FromClientDeviceAudioPlayerGetResponse)
				case rpcpb.ClientTool_CLIENT_TOOL_AUDIOPLAYER_PLAY:
					plays.Add(1)
					params, err := req.Params.AsClientDeviceAudioPlayerPlayRequest()
					if err != nil {
						return nil, err
					}
					if (params.Index == nil) != (tc.wantIndex == nil) || tc.wantIndex != nil && params.GetIndex() != *tc.wantIndex {
						t.Errorf("play index = %v, present = %v", params.GetIndex(), params.Index != nil)
					}
					status := &rpcpb.AudioPlayerStatus{State: "buffering", Repeat: "off", PlaylistLength: 3, CurrentIndex: new(params.GetIndex()), PlaylistRevision: 7}
					return newRPCResultResponse(req.Id, &rpcpb.ClientDeviceAudioPlayerPlayResponse{Value: status}, (*rpcapi.RPCPayload).FromClientDeviceAudioPlayerPlayResponse)
				default:
					return nil, fmt.Errorf("unexpected player tool %v", tool)
				}
			})
			invoke := device.dispatch
			device.dispatch = func(ctx context.Context, req *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
				if req.Method == rpcapi.RPCMethodClientToolV0List {
					list := &rpcpb.ClientToolV0ListResponse{Tools: []rpcpb.ClientTool{rpcpb.ClientTool_CLIENT_TOOL_AUDIOPLAYER_PLAY, rpcpb.ClientTool_CLIENT_TOOL_AUDIOPLAYER_GET}}
					return newRPCResultResponse(req.Id, list, (*rpcapi.RPCPayload).FromClientToolV0ListResponse)
				}
				return invoke(ctx, req)
			}
			f.manager.SetPeerUp(f.owner, device)
			inv := agenthost.ToolkitInvoker{
				Catalog: &toolcatalog.Catalog{Devices: &runtimeDevices{public: f.public}},
				Owner:   func(context.Context) (string, error) { return f.owner.String(), nil },
				Scope: func(context.Context, string) (apitypes.RuntimeProfile, []string, error) {
					if tc.restriction == "narrow" || tc.restriction == "revoke" && reads.Load() > 0 {
						return profile, all[:1], nil
					}
					return profile, all, nil
				},
			}
			args := tc.args
			if args == "" {
				args = "{}"
			}
			got, err := inv.InvokeTool(ctx, "music_play", json.RawMessage(args))
			if err != nil || strings.Contains(string(got), "device_failure") != tc.wantError || reads.Load() != tc.wantReads ||
				(tc.wantError && plays.Load() != 0) || (!tc.wantError && (plays.Load() != 1 || !strings.Contains(string(got), "buffering"))) {
				t.Fatalf("play result %s, %v, reads=%d plays=%d", got, err, reads.Load(), plays.Load())
			}
		})
	}
}

func TestRuntimeToolQueueReauthorizesBeforeDeviceRequest(t *testing.T) {
	for _, source := range []string{"mhs", "client_tool"} {
		for _, change := range []string{"unchanged", "binding_removed", "profile_updated", "scope_revoked"} {
			t.Run(source+"/"+change, func(t *testing.T) {
				ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
				defer cancel()
				f := newDeviceHTTPFixture(t)
				profile, err := f.profiles.ResolveOwnerProfile(ctx, f.owner.String())
				if err != nil {
					t.Fatal(err)
				}
				binding := apitypes.RuntimeProfileToolBinding{ClientTool: &apitypes.RuntimeProfileClientTool{Name: "audioplayer.stop"}}
				arguments := json.RawMessage(`{}`)
				device := newFakeToolConn(func(_ context.Context, _ rpcpb.ClientTool, req *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
					return newRPCResultResponse(req.Id, &rpcpb.ClientDeviceAudioPlayerStopResponse{Value: &rpcpb.AudioPlayerStatus{State: "stopped", Repeat: "off", PlaylistRevision: 1}}, (*rpcapi.RPCPayload).FromClientDeviceAudioPlayerStopResponse)
				})
				if source == "mhs" {
					profile.Spec.Mhs = &apitypes.RuntimeProfileMhs{V0: &apitypes.MhsV0Manifest{Devices: []apitypes.MhsV0Device{{Id: "screen", Hwd: apitypes.MhsV0DeviceHwdDisplay}}}}
					binding = apitypes.RuntimeProfileToolBinding{Mhs: &apitypes.RuntimeProfileMhsTool{Id: "screen", Operation: apitypes.RuntimeProfileMhsToolOperationWrite, Fields: &[]string{"brightness_percent"}}}
					arguments = json.RawMessage(`{"brightness_percent":40}`)
					device = newFakeDeviceConn(func(_ context.Context, req *rpcapi.RPCRequest) (*rpcapi.RPCResponse, error) {
						payload, err := proto.Marshal(&rpcpb.DisplayHwdWriteResponse{Applied: &rpcpb.DisplayHwdReadResponse{BrightnessPercent: new(uint32(40))}})
						if err != nil {
							return nil, err
						}
						return newRPCResultResponse(req.Id, &rpcpb.ClientMhsV0WriteResponse{Payload: payload}, (*rpcapi.RPCPayload).FromClientMhsV0WriteResponse)
					})
				}
				binding.I18n = map[string]apitypes.RuntimeProfileI18nText{"en": {DisplayName: "Operation"}, "zh-CN": {DisplayName: "操作"}}
				profile.Spec.Resources.Tools = &map[string]apitypes.RuntimeProfileToolBinding{"operation": binding}
				put := func() {
					t.Helper()
					result, err := f.profiles.PutRuntimeProfile(ctx, adminhttp.PutRuntimeProfileRequestObject{Id: profile.Id, Body: &adminhttp.RuntimeProfileUpsert{Id: profile.Id, Spec: profile.Spec}})
					if err != nil {
						t.Fatal(err)
					}
					updated, ok := result.(adminhttp.PutRuntimeProfile200JSONResponse)
					if !ok {
						data, _ := json.Marshal(result)
						t.Fatalf("Profile update: %s", data)
					}
					profile = apitypes.RuntimeProfile(updated)
				}
				put()
				f.manager.SetPeerUp(f.owner, device)
				_, target, schema, err := toolcatalog.BindingSchema(profile, binding)
				if err != nil {
					t.Fatal(err)
				}
				var allowed atomic.Bool
				allowed.Store(true)
				candidate := toolcatalog.Tool{Alias: "operation", Source: source, Target: target, Schema: schema, Binding: binding, Authorize: func(context.Context, ...string) error {
					if !allowed.Load() {
						return errors.New("Workflow scope revoked")
					}
					return nil
				}}
				release, err := f.control.locks.Acquire(ctx, f.owner)
				if err != nil {
					t.Fatal(err)
				}
				defer release()
				queued := &runtimeQueueContext{Context: ctx, waiting: make(chan struct{})}
				snapshot := profile
				done := make(chan error, 1)
				go func() {
					_, err := (&runtimeDevices{public: f.public}).Invoke(queued, f.owner.String(), snapshot, candidate, arguments)
					done <- err
				}()
				select {
				case <-queued.waiting:
				case <-ctx.Done():
					t.Fatal("Tool did not enter the owner queue")
				}
				if device.calls.Load() != 0 {
					t.Fatal("queued Tool reached the device")
				}
				switch change {
				case "binding_removed":
					delete(*profile.Spec.Resources.Tools, candidate.Alias)
					put()
				case "profile_updated":
					profile.Spec.AppConfig = &apitypes.RuntimeProfileAppConfig{"queue-test": "true"}
					put()
				case "scope_revoked":
					allowed.Store(false)
				}
				release()
				select {
				case err = <-done:
				case <-ctx.Done():
					t.Fatal("queued Tool did not finish")
				}
				if change == "unchanged" {
					if err != nil || device.calls.Load() != 1 {
						t.Fatalf("authorized control: error=%v calls=%d", err, device.calls.Load())
					}
				} else {
					var rejected *toolcatalog.InvocationError
					if !errors.As(err, &rejected) || rejected.Code != "TOOL_UNAVAILABLE" || device.calls.Load() != 0 {
						t.Fatalf("revoked Tool: error=%v calls=%d", err, device.calls.Load())
					}
				}
			})
		}
	}
}
