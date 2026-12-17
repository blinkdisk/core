package server_test

import (
	"net/url"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/apiclient"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
)

func TestPolicyPauseAPI(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	srv := servertesting.StartServer(t, env, false)
	cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
		BaseURL:                             srv.BaseURL,
		TrustedServerCertificateFingerprint: srv.TrustedServerCertificateFingerprint,
		Username:                            servertesting.TestUIUsername, Password: servertesting.TestUIPassword,
	})
	require.NoError(t, err)
	require.NoError(t, cli.FetchCSRFTokenForTesting(ctx))

	// A malformed narrower target must never be treated as a vault-wide pause.
	for _, q := range []string{"?host=", "?host=a&host=b", "?host=a&path=p", "?userName=u", "?wrong=value", "?host=a&userName=u&path="} {
		require.Error(t, cli.Put(ctx, "policy/pause"+q, map[string]bool{"paused": true}, &serverapi.Empty{}))
	}
	for _, req := range []any{struct{}{}, map[string]string{"paused": "true"}, map[string]any{"paused": nil}} {
		require.Error(t, cli.Put(ctx, "policy/pause", req, &serverapi.Empty{}))
	}

	src := env.LocalPathSourceInfo(testutil.TempDirectory(t))
	host := url.Values{"host": {src.Host}}
	profile := url.Values{"host": {src.Host}, "userName": {src.UserName}}
	source := url.Values{"host": {src.Host}, "userName": {src.UserName}, "path": {src.Path}}
	put := func(q url.Values, paused bool) error {
		t.Helper()
		return cli.Put(ctx, "policy/pause?"+q.Encode(), map[string]bool{"paused": paused}, &serverapi.Empty{})
	}
	resolve := func() *serverapi.ResolvePolicyResponse {
		t.Helper()
		resp, err := serverapi.ResolvePolicy(ctx, cli, src, &serverapi.ResolvePolicyRequest{NumUpcomingSnapshotTimes: 1})
		require.NoError(t, err)
		return resp
	}
	require.Error(t, put(source, true))
	require.False(t, resolve().Effective.Paused)

	schedule := policy.SchedulingPolicy{Cron: []string{"0 8 * * MON"}, IntervalSeconds: 3600}
	settings := &policy.Policy{Name: "first", SchedulingPolicy: schedule}
	mustSetPolicy(t, cli, src, settings)
	require.NoError(t, put(source, true))
	require.NoError(t, put(source, true))
	require.True(t, resolve().Defined.Paused)
	require.Empty(t, resolve().UpcomingSnapshotTimes)
	require.Equal(t, schedule, resolve().Defined.SchedulingPolicy)

	// A stale form submission cannot toggle the independent hold.
	settings.Name = "changed"
	mustSetPolicy(t, cli, src, settings)
	require.True(t, resolve().Defined.Paused)

	for _, q := range []url.Values{profile, host, nil} {
		require.NoError(t, put(q, true))
	}
	for _, tc := range []struct {
		query  url.Values
		origin snapshot.SourceInfo
	}{
		{nil, policy.GlobalPolicySourceInfo},
		{host, snapshot.SourceInfo{Host: src.Host}},
		{profile, snapshot.SourceInfo{Host: src.Host, UserName: src.UserName}},
		{source, src},
	} {
		resp := resolve()
		require.True(t, resp.Effective.Paused)
		require.Equal(t, tc.origin, resp.Definition.Paused)
		require.NoError(t, put(tc.query, false))
	}
	final := resolve()
	require.False(t, final.Effective.Paused)
	require.Equal(t, "changed", final.Defined.Name)
	require.Equal(t, schedule, final.Defined.SchedulingPolicy)
	require.Len(t, final.UpcomingSnapshotTimes, 1)
}
