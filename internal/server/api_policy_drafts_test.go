package server_test

import (
	"context"
	"net/url"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/apiclient"
	"github.com/kopia/kopia/internal/mockfs"
	"github.com/kopia/kopia/internal/repotesting"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/internal/servertesting"
	"github.com/kopia/kopia/internal/testutil"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
	"github.com/kopia/kopia/snapshot/upload"
)

func draftClient(t *testing.T, ctx context.Context, env *repotesting.Environment) *apiclient.KopiaAPIClient {
	t.Helper()
	srv := servertesting.StartServer(t, env, false)
	cli, err := apiclient.NewKopiaAPIClient(apiclient.Options{
		BaseURL: srv.BaseURL, Username: servertesting.TestUIUsername, Password: servertesting.TestUIPassword,
	})
	require.NoError(t, err)
	require.NoError(t, cli.FetchCSRFTokenForTesting(ctx))

	return cli
}

func draftQuery(src snapshot.SourceInfo) string {
	return "?" + url.Values{"host": {src.Host}, "userName": {src.UserName}, "path": {src.Path}}.Encode()
}

func TestDraftIsNeverASource(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	cli := draftClient(t, ctx, env)
	src := env.LocalPathSourceInfo(testutil.TempDirectory(t))
	q := draftQuery(src)
	draft := "policy/draft" + q
	p := &policy.Policy{Name: "new", SchedulingPolicy: policy.SchedulingPolicy{IntervalSeconds: 3600}}
	require.NoError(t, cli.Post(ctx, draft, p, nil))
	require.Error(t, cli.Post(ctx, draft, p, nil))

	p.Name = "changed"
	p.FilesPolicy.IgnoreRules = []string{"*.private"}
	require.NoError(t, cli.Put(ctx, draft, p, nil))
	var saved policy.Policy
	require.NoError(t, cli.Get(ctx, draft, nil, &saved))
	require.Equal(t, *p, saved)

	policies, err := serverapi.ListPolicies(ctx, cli, &src)
	require.NoError(t, err)
	require.Empty(t, policies.Policies)
	var withDrafts serverapi.PoliciesResponse
	require.NoError(t, cli.Get(ctx, "policies"+q+"&includeDrafts=true", nil, &withDrafts))
	require.Len(t, withDrafts.Policies, 1)
	require.True(t, withDrafts.Policies[0].Draft)
	require.Equal(t, src, withDrafts.Policies[0].Target)
	var sources serverapi.SourcesResponse
	require.NoError(t, cli.Get(ctx, "sources?includeDrafts=true", nil, &sources))
	require.Empty(t, sources.Sources)
	require.Equal(t, []snapshot.SourceInfo{src}, sources.Drafts)

	// A draft also must not affect another backup that includes this directory.
	parent := env.LocalPathSourceInfo(filepath.Dir(src.Path))
	tree, err := policy.TreeForSource(ctx, env.Repository, parent)
	require.NoError(t, err)
	child := tree.Child(filepath.Base(src.Path))
	require.True(t, child.IsInherited())
	require.NotContains(t, child.EffectivePolicy().FilesPolicy.IgnoreRules, "*.private")
	require.Error(t, cli.Post(ctx, "sources/upload"+q, nil, nil))
	require.Error(t, cli.Post(ctx, "sources/upload", nil, nil))
	require.Error(t, cli.Put(ctx, "policy"+q, p, nil))
	require.Error(t, cli.Post(ctx, "sources", &serverapi.CreateSnapshotSourceRequest{Path: src.Path, Policy: p}, nil))

	require.NoError(t, cli.Delete(ctx, draft, nil, nil, nil))
	require.Error(t, cli.Get(ctx, draft, nil, &saved))
	require.Error(t, cli.Put(ctx, draft, p, nil))
	require.Error(t, cli.Post(ctx, "policy/draft/activate"+q, p, nil))
	history, err := snapshot.ListSnapshotManifests(ctx, env.Repository, nil, nil)
	require.NoError(t, err)
	require.Empty(t, history)
	require.NoError(t, cli.Post(ctx, draft, p, nil))
}

func TestActivateDraftUsesFinalSettingsAndRealProfile(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	cli := draftClient(t, ctx, env)
	src := env.LocalPathSourceInfo(testutil.TempDirectory(t))
	profile := snapshot.SourceInfo{Host: src.Host, UserName: src.UserName}
	q := draftQuery(src)
	profileURL := url.Values{"host": {src.Host}, "userName": {src.UserName}}
	require.NoError(t, cli.Put(ctx, "policy/pause?"+profileURL.Encode(), map[string]bool{"paused": true}, nil))
	require.NoError(t, cli.Post(ctx, "policy/draft"+q, &policy.Policy{Name: "first"}, nil))
	final := &policy.Policy{Name: "final", FilesPolicy: policy.FilesPolicy{IgnoreRules: []string{"*.bin"}}}
	require.NoError(t, cli.Post(ctx, "policy/draft/activate"+q, final, nil))
	require.Error(t, cli.Get(ctx, "policy/draft"+q, nil, &policy.Policy{}))
	require.Error(t, cli.Post(ctx, "policy/draft"+q, final, nil))
	require.Error(t, cli.Post(ctx, "policy/draft/activate"+q, &policy.Policy{}, nil))

	resp, err := serverapi.ResolvePolicy(ctx, cli, src, &serverapi.ResolvePolicyRequest{NumUpcomingSnapshotTimes: 1})
	require.NoError(t, err)
	require.Equal(t, final.Name, resp.Defined.Name)
	require.Equal(t, final.FilesPolicy.IgnoreRules, resp.Defined.FilesPolicy.IgnoreRules)
	require.True(t, resp.Effective.Paused)
	require.Equal(t, profile, resp.Definition.Paused)
	require.Empty(t, resp.UpcomingSnapshotTimes)
	sources, err := serverapi.ListSources(ctx, cli, nil)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 1)
	require.Equal(t, src, sources.Sources[0].Source)
	require.Error(t, cli.Post(ctx, "sources/upload"+q, nil, nil))
}

func TestDraftActivationSchedulesOnlyDueBackups(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	cli := draftClient(t, ctx, env)
	dir := testutil.TempDirectory(t)
	activate := func(name string, schedule policy.SchedulingPolicy) snapshot.SourceInfo {
		t.Helper()
		src := env.LocalPathSourceInfo(filepath.Join(dir, name))
		require.NoError(t, os.WriteFile(src.Path, []byte(name), 0o600))
		q := draftQuery(src)
		p := &policy.Policy{}
		require.NoError(t, cli.Post(ctx, "policy/draft"+q, p, nil))
		p.SchedulingPolicy = schedule
		require.NoError(t, cli.Post(ctx, "policy/draft/activate"+q, p, nil))

		return src
	}

	manual := activate("manual.txt", policy.SchedulingPolicy{Manual: policy.NewOptionalBool(true)})
	auto := activate("auto.txt", policy.SchedulingPolicy{IntervalSeconds: 86400})

	// No manual upload or repository refresh should be needed to start a due backup.
	require.Eventually(t, func() bool {
		res, err := serverapi.ListSources(ctx, cli, &auto)
		return err == nil && len(res.Sources) == 1 && res.Sources[0].LastSnapshot != nil
	}, 5*time.Second, 20*time.Millisecond)

	history, err := snapshot.ListSnapshots(ctx, env.Repository, auto)
	require.NoError(t, err)
	require.Len(t, history, 1)
	require.Empty(t, history[0].IncompleteReason)
	sources := mustListSources(t, cli, &manual)
	require.Len(t, sources, 1)
	require.Nil(t, sources[0].NextSnapshotTime)
	require.Nil(t, sources[0].LastSnapshotTask)
}

func TestDraftActivationFailsSafely(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	cli := draftClient(t, ctx, env)
	src := env.LocalPathSourceInfo(filepath.Join(testutil.TempDirectory(t), "missing"))
	q := draftQuery(src)
	p := &policy.Policy{Name: "unfinished"}
	for _, invalid := range []string{"?host=h", q + "&path=extra", q + "&userName=extra", q + "&unknown=true"} {
		require.Error(t, cli.Post(ctx, "policy/draft"+invalid, p, nil))
	}
	remote := src
	remote.Host += "-other"
	remote.Path = testutil.TempDirectory(t)
	require.Error(t, cli.Post(ctx, "policy/draft"+draftQuery(remote), p, nil))
	require.NoError(t, cli.Post(ctx, "policy/draft"+q, p, nil))
	require.Error(t, cli.Post(ctx, "policy/draft/activate"+q, p, nil))
	require.NoError(t, cli.Get(ctx, "policy/draft"+q, nil, &policy.Policy{}))
	require.Error(t, cli.Get(ctx, "policy"+q, nil, &policy.Policy{}))

	// A second client has registered the path while the editor is still open.
	require.NoError(t, repo.WriteSession(ctx, env.Repository, repo.WriteSessionOptions{Purpose: "other client"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		if err := policy.SaveDraft(ctx, w, remote, p, policy.Draft{}); err != nil {
			return err
		}
		return policy.SetPolicy(ctx, w, src, &policy.Policy{Name: "confirmed", Paused: true})
	}))
	require.Error(t, cli.Post(ctx, "policy/draft/activate"+draftQuery(remote), p, nil))
	require.ErrorContains(t, cli.Post(ctx, "policy/draft/activate"+q, p, nil), "already has a backup")
	require.Error(t, cli.Put(ctx, "policy/draft"+q, p, nil))
	pending, err := policy.IsDraftOnly(ctx, env.Repository, src)
	require.NoError(t, err)
	require.False(t, pending)
	require.NoError(t, cli.Delete(ctx, "policy/draft"+q, nil, nil, nil))
	var active policy.Policy
	require.NoError(t, cli.Get(ctx, "policy"+q, nil, &active))
	require.Equal(t, "confirmed", active.Name)
	require.True(t, active.Paused)
}

func TestLegacyDraftHistoryDoesNotScheduleBackups(t *testing.T) {
	ctx, env := repotesting.NewEnvironment(t, repotesting.FormatNotImportant)
	src := env.LocalPathSourceInfo(testutil.TempDirectory(t))
	old := src
	old.UserName = "BLINKDISK-DRAFT-" + src.UserName
	require.NoError(t, repo.WriteSession(ctx, env.Repository, repo.WriteSessionOptions{Purpose: "old version"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		if err := policy.SetPolicy(ctx, w, old, &policy.Policy{Name: "old"}); err != nil {
			return err
		}
		man, err := upload.NewUploader(w).Upload(ctx, mockfs.NewDirectory(), nil, old)
		if err != nil {
			return err
		}
		_, err = snapshot.SaveSnapshot(ctx, w, man)
		return err
	}))

	cli := draftClient(t, ctx, env)
	draft := "policy/draft" + draftQuery(src)
	var p policy.Policy
	require.NoError(t, cli.Get(ctx, draft, nil, &p))
	require.Equal(t, "old", p.Name)
	before, err := serverapi.ListSources(ctx, cli, nil)
	require.NoError(t, err)
	require.Empty(t, before.Sources)
	p.Name = "migrated"
	require.NoError(t, cli.Put(ctx, draft, &p, nil))
	require.Error(t, cli.Get(ctx, "policy"+draftQuery(old), nil, &policy.Policy{}))
	require.NoError(t, cli.Delete(ctx, draft, nil, nil, nil))
	require.NoError(t, cli.Post(ctx, "refresh", nil, nil))
	var after serverapi.SourcesResponse
	require.NoError(t, cli.Get(ctx, "sources?includeDrafts=true", nil, &after))
	require.Empty(t, after.Sources)
	require.Empty(t, after.Drafts)
	history, err := snapshot.ListSnapshotManifests(ctx, env.Repository, &old, nil)
	require.NoError(t, err)
	require.Len(t, history, 1)

	// The actual profile can still confirm a fresh draft for the same path.
	require.NoError(t, cli.Post(ctx, draft, &p, nil))
	require.NoError(t, cli.Post(ctx, "policy/draft/activate"+draftQuery(src), &p, nil))
	sources, err := serverapi.ListSources(ctx, cli, nil)
	require.NoError(t, err)
	require.Len(t, sources.Sources, 1)
	require.Equal(t, src, sources.Sources[0].Source)
}
