package gizclaw

import (
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"strings"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/apitypes"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/internal/socialutil"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/ai/workflow/agents/sfu"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/runtime/peerresource"
	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/services/system/ownership"
	"github.com/GizClaw/gizclaw-go/pkgs/gizlog"
	"github.com/GizClaw/gizclaw-go/pkgs/giznet"
	"github.com/GizClaw/gizclaw-go/pkgs/store/kv"
)

// sfuBindings returns the composite resolver that answers whether a Peer may
// attach to a Workspace's SFU Room right now. Friend bindings are consulted
// first, then Friend Group bindings; a Workspace neither service owns resolves
// to sfu.ErrNotBound.
func (m *Manager) sfuBindings() managerSFUBindings {
	return managerSFUBindings{manager: m}
}

type managerSFUBindings struct {
	manager *Manager
}

// sfuBindingNameResolver resolves an SFU binding by the Peer-visible Workspace
// name. The Social services own the name-to-binding mapping in the shared
// Social KV, so a run selection can be checked without consulting the
// Server-local Workspace catalog, whose name index is scoped by owner.
type sfuBindingNameResolver interface {
	ResolveSFUWorkspaceBindingByName(context.Context, string, string) (socialutil.SFUWorkspaceBinding, error)
}

func (r managerSFUBindings) ResolveSFUWorkspaceBinding(
	ctx context.Context,
	workspaceID, peerPublicKey string,
) (socialutil.SFUWorkspaceBinding, error) {
	m := r.manager
	if m == nil {
		return socialutil.SFUWorkspaceBinding{}, sfu.ErrNotBound
	}
	if m.sfuBindingResolver != nil {
		return m.sfuBindingResolver.ResolveSFUWorkspaceBinding(ctx, workspaceID, peerPublicKey)
	}
	return r.resolve(func(resolver sfu.BindingResolver) (socialutil.SFUWorkspaceBinding, error) {
		return resolver.ResolveSFUWorkspaceBinding(ctx, workspaceID, peerPublicKey)
	})
}

// ResolveSFUWorkspaceBindingByName is ResolveSFUWorkspaceBinding keyed by the
// Peer-visible Workspace name of the run selection.
func (r managerSFUBindings) ResolveSFUWorkspaceBindingByName(
	ctx context.Context,
	workspaceName, peerPublicKey string,
) (socialutil.SFUWorkspaceBinding, error) {
	m := r.manager
	if m == nil {
		return socialutil.SFUWorkspaceBinding{}, sfu.ErrNotBound
	}
	if m.sfuBindingResolver != nil {
		byName, ok := m.sfuBindingResolver.(sfuBindingNameResolver)
		if !ok {
			return socialutil.SFUWorkspaceBinding{}, errors.New("gizclaw: SFU binding resolver cannot resolve Workspace names")
		}
		return byName.ResolveSFUWorkspaceBindingByName(ctx, workspaceName, peerPublicKey)
	}
	return r.resolve(func(resolver sfu.BindingResolver) (socialutil.SFUWorkspaceBinding, error) {
		byName, ok := resolver.(sfuBindingNameResolver)
		if !ok {
			return socialutil.SFUWorkspaceBinding{}, kv.ErrNotFound
		}
		return byName.ResolveSFUWorkspaceBindingByName(ctx, workspaceName, peerPublicKey)
	})
}

// resolve consults the Friend service first, then the Friend Group service.
// A Workspace neither service owns resolves to sfu.ErrNotBound.
func (r managerSFUBindings) resolve(lookup func(sfu.BindingResolver) (socialutil.SFUWorkspaceBinding, error)) (socialutil.SFUWorkspaceBinding, error) {
	m := r.manager
	var resolvers []sfu.BindingResolver
	if m.Friends != nil {
		resolvers = append(resolvers, m.Friends)
	}
	if m.FriendGroups != nil {
		resolvers = append(resolvers, m.FriendGroups)
	}
	for _, resolver := range resolvers {
		binding, err := lookup(resolver)
		if err == nil {
			return binding, nil
		}
		if !errors.Is(err, kv.ErrNotFound) {
			return socialutil.SFUWorkspaceBinding{}, err
		}
	}
	return socialutil.SFUWorkspaceBinding{}, sfu.ErrNotBound
}

// sfuInputAccess classifies one inbound turn for the named Workspace. The
// first result reports whether the Workspace is an SFU Workspace; the second is
// the denial the Peer must receive, or nil when input may flow. The check
// first recognizes ordinary owner-scoped Workspaces locally. Social Workspaces
// use the authoritative binding by name because their local catalog copy may
// be absent when accessed from another Server.
func (m *Manager) sfuInputAccess(
	ctx context.Context,
	caller giznet.PublicKey,
	workspaceName string,
) (bool, *inputAccessError) {
	if m == nil {
		return false, sfuAccessCheckFailedError()
	}
	workspaceName = strings.TrimSpace(workspaceName)
	// An exact owner-scoped ordinary Workspace needs no Social membership
	// lookup. Shared Workspaces may not yet be materialized on this Server,
	// so an absent local record still goes through the authoritative resolver.
	if catalog, ok := m.Workspaces.(interface {
		GetWorkspaceByName(context.Context, string) (apitypes.Workspace, error)
	}); ok {
		item, err := catalog.GetWorkspaceByName(ownership.WithOwner(ctx, caller.String()), workspaceName)
		if err == nil && strings.TrimSpace(item.WorkflowId) != socialutil.SFUWorkflowID {
			return false, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			slog.Log(gizlog.WithPeerPublicKey(ctx, caller.String()), permissionFailureLogLevel(err), "gizclaw: input permission lookup failed", "stage", "local_workspace", "timeout", errors.Is(err, context.DeadlineExceeded), "canceled", errors.Is(err, context.Canceled))
		}
	}
	_, err := m.sfuBindings().ResolveSFUWorkspaceBindingByName(ctx, workspaceName, caller.String())
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, sfu.ErrNotBound):
		return m.unboundInputAccess(ctx, caller, workspaceName)
	case errors.Is(err, sfu.ErrNotMember), errors.Is(err, sfu.ErrRevoked):
		return true, sfuAccessRevokedError()
	default:
		slog.Log(gizlog.WithPeerPublicKey(ctx, caller.String()), permissionFailureLogLevel(err), "gizclaw: input permission lookup failed", "stage", "social_binding", "timeout", errors.Is(err, context.DeadlineExceeded), "canceled", errors.Is(err, context.Canceled))
		return true, sfuAccessCheckFailedError()
	}
}

// unboundInputAccess classifies a selected Workspace that no Social binding
// answers for. An ordinary Workflow Workspace admits input through the usual
// path. A Workspace bound to the built-in SFU Workflow whose Social binding
// has disappeared must not: the membership check is the only thing between a
// revoked Peer and the Room, so its input is refused instead of falling
// through to the Workflow path. The Workspace catalog is Server-local and
// materialized on demand, so a record this Server cannot resolve is refused
// the same way rather than admitted.
func (m *Manager) unboundInputAccess(
	ctx context.Context,
	caller giznet.PublicKey,
	workspaceName string,
) (bool, *inputAccessError) {
	if m.Workspaces == nil {
		return true, sfuAccessCheckFailedError()
	}
	resources := &peerresource.Server{Caller: caller, Workspaces: m.Workspaces}
	item, err := resources.ResolveWorkspaceForAccessCheck(ctx, workspaceName)
	switch {
	case err != nil:
		slog.Log(gizlog.WithPeerPublicKey(ctx, caller.String()), permissionFailureLogLevel(err), "gizclaw: input permission lookup failed", "stage", "unbound_workspace", "timeout", errors.Is(err, context.DeadlineExceeded), "canceled", errors.Is(err, context.Canceled))
		return true, sfuAccessCheckFailedError()
	case strings.TrimSpace(item.WorkflowId) == socialutil.SFUWorkflowID:
		return true, sfuAccessRevokedError()
	default:
		return false, nil
	}
}

// allowSFURestrictedReload admits a reload of a Workspace the Peer does not
// own when the Peer is a current member of the Social resource bound to it.
// SFU Workspaces are the only membership-scoped Workspaces.
func (m *Manager) allowSFURestrictedReload(ctx context.Context, caller giznet.PublicKey, workspaceName string) bool {
	if m == nil {
		return false
	}
	_, err := m.sfuBindings().ResolveSFUWorkspaceBindingByName(ctx, strings.TrimSpace(workspaceName), caller.String())
	return err == nil
}
