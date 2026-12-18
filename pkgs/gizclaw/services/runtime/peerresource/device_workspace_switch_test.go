package peerresource

import (
	"slices"
	"testing"
	"time"

	"github.com/GizClaw/gizclaw-go/pkgs/gizclaw/api/peerhttp"
)

func TestSwitchAliasesUseActualSelection(t *testing.T) {
	now := time.Unix(100, 0)
	current := peerhttp.DeviceWorkspace{Id: "active", Name: "a", Available: true, WorkflowName: new("chat"), LastActiveAt: now}
	items := []peerhttp.DeviceWorkspace{
		{Id: "b", Name: "b", Available: true, WorkflowName: new("chat"), LastActiveAt: now},
		current,
		{Id: "c", Name: "c", System: true, Available: true, WorkflowName: new("room")},
		{Id: "d", Name: "d", WorkflowName: new("removed")},
		{Id: "e", Name: "e", Available: true},
		{Id: "f", Name: "f", Available: true, WorkflowName: new("story")},
		{Id: "g", Name: "g", Available: true, WorkflowName: new("story")},
	}
	if got := switchAliases(items, current.Id); !slices.Equal(got, []string{"story"}) {
		t.Fatalf("offered self, system, missing, or duplicate target: %v", got)
	}
	items[0].LastActiveAt = now.Add(time.Second)
	got := switchAliases(items, current.Id)
	slices.Sort(got)
	if !slices.Equal(got, []string{"chat", "story"}) {
		t.Fatalf("did not use most recently active workspace: %v", got)
	}
}
