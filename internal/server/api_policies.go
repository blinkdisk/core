package server

import (
	"context"
	"encoding/json"
	"net/url"
	"time"

	"github.com/pkg/errors"

	"github.com/kopia/kopia/internal/clock"
	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
)

func handlePolicyList(ctx context.Context, rc requestContext) (any, *apiError) {
	policies, err := policy.ListPolicies(ctx, rc.rep)
	if err != nil {
		return nil, internalServerError(err)
	}

	resp := &serverapi.PoliciesResponse{
		Policies: []*serverapi.PolicyListEntry{},
	}

	for _, pol := range policies {
		target := pol.Target()
		if policy.IsLegacyDraft(rc.rep, target) || !sourceMatchesURLFilter(target, rc.req.URL.Query()) {
			continue
		}

		resp.Policies = append(resp.Policies, &serverapi.PolicyListEntry{
			ID:     pol.ID(),
			Target: target,
			Policy: pol,
		})
	}

	if rc.queryParam("includeDrafts") == "true" {
		drafts, err := policy.ListDrafts(ctx, rc.rep)
		if err != nil {
			return nil, internalServerError(err)
		}

		for target, draft := range drafts {
			if !sourceMatchesURLFilter(target, rc.req.URL.Query()) {
				continue
			}

			p, err := draft.Load(ctx, rc.rep)
			if err != nil {
				return nil, internalServerError(err)
			}

			resp.Policies = append(resp.Policies, &serverapi.PolicyListEntry{
				ID: p.ID(), Target: target, Policy: p, Draft: true,
			})
		}
	}

	return resp, nil
}

func getSnapshotSourceFromURL(u *url.URL) snapshot.SourceInfo {
	host := u.Query().Get("host")
	path := u.Query().Get("path")
	username := u.Query().Get("userName")

	return snapshot.SourceInfo{
		Host:     host,
		Path:     path,
		UserName: username,
	}
}

func handlePolicyGet(ctx context.Context, rc requestContext) (any, *apiError) {
	pol, err := policy.GetDefinedPolicy(ctx, rc.rep, getSnapshotSourceFromURL(rc.req.URL))
	if errors.Is(err, policy.ErrPolicyNotFound) {
		return nil, requestError(serverapi.ErrorNotFound, "policy not found")
	}

	return pol, nil
}

func handlePolicyResolve(ctx context.Context, rc requestContext) (any, *apiError) {
	var req serverapi.ResolvePolicyRequest

	if err := json.Unmarshal(rc.body, &req); err != nil {
		return nil, unableToDecodeRequest(err)
	}

	target := getSnapshotSourceFromURL(rc.req.URL)

	// build a list of parents
	policies, err := policy.GetPolicyHierarchy(ctx, rc.rep, target, nil)
	if err != nil {
		return nil, internalServerError(err)
	}

	resp := &serverapi.ResolvePolicyResponse{
		Defined: policies[0],
	}

	if req.Updates != nil {
		policies[0] = req.Updates
		policies[0].Labels = policy.LabelsForSource(target)
	}

	resp.Effective, resp.Definition = policy.MergePolicies(policies, target)
	resp.UpcomingSnapshotTimes = []time.Time{}

	if err := policy.ValidateSchedulingPolicy(policies[0].SchedulingPolicy); err != nil {
		resp.SchedulingError = err.Error()
	}

	now := clock.Now().Local()

	for range req.NumUpcomingSnapshotTimes {
		if resp.Effective.Paused {
			break
		}

		st, ok := resp.Effective.SchedulingPolicy.NextSnapshotTime(now, now)
		if !ok {
			break
		}

		resp.UpcomingSnapshotTimes = append(resp.UpcomingSnapshotTimes, st)
		now = st.Add(1 * time.Second)
	}

	return resp, nil
}

func handlePolicyDelete(ctx context.Context, rc requestContext) (any, *apiError) {
	if _, ok := rc.rep.(repo.RepositoryWriter); !ok {
		return nil, repositoryNotWritableError()
	}

	sourceInfo := getSnapshotSourceFromURL(rc.req.URL)

	if err := repo.WriteSession(ctx, rc.rep, repo.WriteSessionOptions{
		Purpose: "PolicyDelete",
	}, func(ctx context.Context, w repo.RepositoryWriter) error {
		return errors.Wrap(policy.RemovePolicy(ctx, w, sourceInfo), "unable to delete policy")
	}); err != nil {
		return nil, internalServerError(err)
	}

	rc.srv.Refresh()

	return &serverapi.Empty{}, nil
}

func handlePolicyPut(ctx context.Context, rc requestContext) (any, *apiError) {
	newPolicy := &policy.Policy{}
	if err := json.Unmarshal(rc.body, newPolicy); err != nil {
		return nil, requestError(serverapi.ErrorMalformedRequest, "malformed request body")
	}

	return updatePolicy(ctx, rc, newPolicy, nil)
}

func handlePolicyPause(ctx context.Context, rc requestContext) (any, *apiError) {
	var req struct {
		Paused *bool `json:"paused"`
	}

	if err := json.Unmarshal(rc.body, &req); err != nil || req.Paused == nil {
		return nil, requestError(serverapi.ErrorMalformedRequest, "expected a boolean paused value")
	}

	// Missing target fields widen the pause. Only an empty query means the entire vault.
	q, err := url.ParseQuery(rc.req.URL.RawQuery)
	if err != nil || len(q) > 3 || (len(q) == 0 && rc.req.URL.RawQuery != "") {
		return nil, requestError(serverapi.ErrorMalformedRequest, "invalid pause target")
	}

	for _, key := range []string{"host", "userName", "path"}[:len(q)] {
		if len(q[key]) != 1 || q.Get(key) == "" {
			return nil, requestError(serverapi.ErrorMalformedRequest, "invalid pause target")
		}
	}

	return updatePolicy(ctx, rc, nil, req.Paused)
}

func updatePolicy(ctx context.Context, rc requestContext, settings *policy.Policy, paused *bool) (any, *apiError) {
	if _, ok := rc.rep.(repo.RepositoryWriter); !ok {
		return nil, repositoryNotWritableError()
	}

	// Read changes from other computers before replacing the manifest. A stale
	// settings form must never clear a pause or reinstate an old one.
	if err := rc.rep.Refresh(ctx); err != nil {
		return nil, internalServerError(err)
	}

	target := getSnapshotSourceFromURL(rc.req.URL)
	err := repo.WriteSession(ctx, rc.rep, repo.WriteSessionOptions{Purpose: "PolicyPut"}, func(ctx context.Context, w repo.RepositoryWriter) error {
		current, err := policy.GetDefinedPolicy(ctx, w, target)
		if errors.Is(err, policy.ErrPolicyNotFound) {
			if target.Path != "" {
				if err := rejectPendingDraft(ctx, w, target); err != nil {
					return err
				}
			}

			if paused != nil && *paused && target.Path != "" {
				// Historic sources can have snapshots without a policy. Never
				// register a new path as a side effect of pressing Pause.
				history, listErr := snapshot.ListSnapshotManifests(ctx, w, &target, nil)
				if listErr != nil {
					return errors.Wrap(listErr, "unable to check backup source")
				}
				if len(history) == 0 {
					return policy.ErrPolicyNotFound
				}
			}

			current = &policy.Policy{}
		} else if err != nil {
			return errors.Wrap(err, "unable to load policy")
		}

		if paused != nil {
			if current.Paused == *paused {
				return nil
			}
			current.Paused = *paused
		} else {
			settings.Paused = current.Paused
			current = settings
		}

		return errors.Wrap(policy.SetPolicy(ctx, w, target, current), "unable to set policy")
	})
	if errors.Is(err, errDraftConflict) {
		return nil, draftConflictError()
	}
	if errors.Is(err, policy.ErrPolicyNotFound) {
		return nil, requestError(serverapi.ErrorNotFound, "backup source not found")
	}
	if err != nil {
		return nil, internalServerError(err)
	}

	if err := rc.srv.refreshRepository(); err != nil {
		return nil, internalServerError(err)
	}

	return &serverapi.Empty{}, nil
}
