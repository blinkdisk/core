package policy

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/snapshot"
)

func TestPausedPolicyHierarchy(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	rep := env.RepositoryWriter
	host := snapshot.SourceInfo{Host: "host"}
	user := snapshot.SourceInfo{Host: host.Host, UserName: "user"}
	src := snapshot.SourceInfo{Host: user.Host, UserName: user.UserName, Path: "/photos"}
	nested := snapshot.SourceInfo{Host: user.Host, UserName: user.UserName, Path: "/photos/events"}
	schedule := SchedulingPolicy{IntervalSeconds: 86400, RunMissed: NewOptionalBool(true)}
	require.NoError(t, SetPolicy(ctx, rep, src, &Policy{Paused: true, NoParent: true, SchedulingPolicy: schedule}))

	for _, target := range []snapshot.SourceInfo{src, user, host, GlobalPolicySourceInfo} {
		if target != src {
			require.NoError(t, SetPolicy(ctx, rep, target, &Policy{Paused: true}))
		}

		eff, def, _, err := GetEffectivePolicy(ctx, rep, src)
		require.NoError(t, err)
		require.True(t, eff.Paused)
		require.Equal(t, target, def.Paused)
		require.Equal(t, schedule, eff.SchedulingPolicy)

		child, childDef, _, err := GetEffectivePolicy(ctx, rep, nested)
		require.NoError(t, err)
		require.Equal(t, target != src, child.Paused)
		if child.Paused {
			require.Equal(t, target, childDef.Paused)
		}

		// Resolving an edit at the highest held level really clears it, even
		// when the target is host/global and has no path.
		preview, _, _, err := GetEffectivePolicyWithOverride(ctx, rep, target, &Policy{})
		require.NoError(t, err)
		require.False(t, preview.Paused)
	}

	eff, def, _, err := GetEffectivePolicyWithOverride(ctx, rep, src, &Policy{})
	require.NoError(t, err)
	require.True(t, eff.Paused)
	require.Equal(t, GlobalPolicySourceInfo, def.Paused)
}

func TestPausedPolicyOmittedByDefault(t *testing.T) {
	var old Policy
	require.NoError(t, json.Unmarshal([]byte(`{"scheduling":{"manual":true},"name":"Legacy"}`), &old))
	require.False(t, old.Paused)
	require.True(t, old.SchedulingPolicy.Manual.OrDefault(false))
	require.NotContains(t, old.String(), `"paused"`)

	old.Paused = true
	require.Contains(t, old.String(), `"paused": true`)
	require.True(t, old.SchedulingPolicy.Manual.OrDefault(false))
}
