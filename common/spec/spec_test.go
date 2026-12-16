//go:build !integration

package spec

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestStepWhen_OnSuccessOnFailure(t *testing.T) {
	tests := map[string]struct {
		when      StepWhen
		onSuccess bool
		onFailure bool
	}{
		"empty defaults to on_success": {when: "", onSuccess: true, onFailure: false},
		"on_success":                   {when: StepWhenOnSuccess, onSuccess: true, onFailure: false},
		"on_failure":                   {when: StepWhenOnFailure, onSuccess: false, onFailure: true},
		"always":                       {when: StepWhenAlways, onSuccess: true, onFailure: true},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, tc.onSuccess, tc.when.OnSuccess())
			require.Equal(t, tc.onFailure, tc.when.OnFailure())
		})
	}
}

func Test_Image_ExecutorOptions_GetUIDGID(t *testing.T) {
	tests := map[string]struct {
		kubernetesOptions func() *ImageKubernetesOptions
		expectedError     bool
		expectedUID       int64
		expectedGID       int64
	}{
		"empty user": {
			kubernetesOptions: func() *ImageKubernetesOptions {
				return &ImageKubernetesOptions{
					User: "",
				}
			},
		},
		"only user": {
			kubernetesOptions: func() *ImageKubernetesOptions {
				return &ImageKubernetesOptions{
					User: "1000",
				}
			},
			expectedUID: int64(1000),
		},
		"uid and gid": {
			kubernetesOptions: func() *ImageKubernetesOptions {
				return &ImageKubernetesOptions{
					User: "1000:1000",
				}
			},
			expectedUID: int64(1000),
			expectedGID: int64(1000),
		},
		"invalid user": {
			kubernetesOptions: func() *ImageKubernetesOptions {
				return &ImageKubernetesOptions{
					User: "gitlab-runner",
				}
			},
			expectedError: true,
		},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			uid, gid, err := tt.kubernetesOptions().GetUIDGID()
			if tt.expectedError {
				require.Error(t, err)
				require.Equal(t, int64(0), uid)
				require.Equal(t, int64(0), gid)
				return
			}

			require.NoError(t, err)
			require.Equal(t, tt.expectedUID, uid)
			require.Equal(t, tt.expectedGID, gid)
		})
	}
}

func TestJob_JobScopedRunnerTokenIsNotEncoded(t *testing.T) {
	// The custom executor writes the encoded job to the job's response file
	encoded, err := json.Marshal(Job{ID: 1, JobScopedRunnerToken: "gljsrt-test"})

	require.NoError(t, err)
	require.NotContains(t, string(encoded), "gljsrt-test")
}

func TestJobInfo_Retry(t *testing.T) {
	var withRetry JobInfo
	require.NoError(t, json.Unmarshal(
		[]byte(`{"retry":{"count":1,"max":2,"when":["runner_system_failure"],"exit_codes":[137]},`+
			`"interruptible":true,"allow_failure":false}`),
		&withRetry,
	))
	require.Equal(t, new(true), withRetry.Interruptible)
	require.Equal(t, new(false), withRetry.AllowFailure)
	require.Equal(
		t,
		&JobRetry{Count: 1, Max: 2, When: []string{"runner_system_failure"}, ExitCodes: []int64{137}},
		withRetry.Retry,
	)

	var withoutRetry JobInfo
	require.NoError(t, json.Unmarshal([]byte(`{"name":"rspec"}`), &withoutRetry))
	require.Nil(t, withoutRetry.Retry)
	require.Nil(t, withoutRetry.Interruptible)
	require.Nil(t, withoutRetry.AllowFailure)
}
