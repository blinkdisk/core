package server

import (
	"encoding/json"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/kopia/kopia/internal/serverapi"
	"github.com/kopia/kopia/repo"
	"github.com/kopia/kopia/snapshot"
	"github.com/kopia/kopia/snapshot/policy"
)

func TestCreateRepositoryWithPartialPolicies(t *testing.T) {
	for _, tc := range []struct {
		name         string
		global, user *policy.Policy
	}{
		{"global only", &policy.Policy{Name: "custom global"}, nil},
		{"user only", nil, &policy.Policy{Name: "custom user"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			dir := t.TempDir()
			s := newPauseServer(t, pauseOff, filepath.Join(dir, "kopia.config"))
			s.options.ConnectOptions = &repo.ConnectOptions{}
			s.options.ConnectOptions.CacheDirectory = filepath.Join(dir, "cache")
			body, err := json.Marshal(serverapi.CreateRepositoryRequest{
				ConnectRepositoryRequest: serverapi.ConnectRepositoryRequest{
					Storage: importStorage(filepath.Join(dir, "repo")), Password: "test-password",
					ClientOptions: repo.ClientOptions{Hostname: "computer", Username: "user"},
				},
				GlobalPolicy: tc.global, UserPolicy: tc.user,
			})
			require.NoError(t, err)

			response, apiErr := handleRepoCreate(ctx, requestContext{srv: s, body: body})
			require.Nil(t, apiErr)
			require.True(t, response.(*serverapi.StatusResponse).Connected)

			s.serverMutex.RLock()
			rep := s.rep
			s.serverMutex.RUnlock()
			global, err := policy.GetDefinedPolicy(ctx, rep, policy.GlobalPolicySourceInfo)
			require.NoError(t, err)
			if tc.global != nil {
				require.Equal(t, tc.global.Name, global.Name)
			} else {
				require.Equal(t, policy.DefaultPolicy.RetentionPolicy, global.RetentionPolicy)
			}
			if tc.user != nil {
				user, err := policy.GetDefinedPolicy(ctx, rep, snapshot.SourceInfo{Host: "computer", UserName: "user"})
				require.NoError(t, err)
				require.Equal(t, tc.user.Name, user.Name)
			}
		})
	}
}
