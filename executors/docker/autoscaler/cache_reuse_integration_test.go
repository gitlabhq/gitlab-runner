//go:build integration && !windows

package autoscaler_test

import (
	"context"
	"fmt"
	"math/rand"
	"strings"
	"sync"
	"testing"

	mobyclient "github.com/moby/moby/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/buildtest"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
	docker_executor "gitlab.com/gitlab-org/gitlab-runner/executors/docker"
	"gitlab.com/gitlab-org/gitlab-runner/executors/docker/autoscaler"
	"gitlab.com/gitlab-org/gitlab-runner/helpers/docker"
)

const cacheDestinationLabel = "com.gitlab.gitlab-runner.destination"

type cacheReuseEnv struct {
	t           *testing.T
	runner      *common.RunnerConfig
	provider    common.ExecutorProvider
	projectID   int64
	destination string

	mu          sync.Mutex
	volumeNames map[string]struct{}
}

func newCacheReuseEnv(t *testing.T, capacityPerInstance int) *cacheReuseEnv {
	runner := newRunnerConfig(t, "bash")
	runner.Autoscaler.CapacityPerInstance = capacityPerInstance
	runner.Autoscaler.MaxUseCount = 100

	env := &cacheReuseEnv{
		t:           t,
		runner:      runner,
		provider:    autoscaler.NewProvider(docker_executor.NewProvider()),
		projectID:   rand.Int63n(1_000_000_000) + 1,
		destination: fmt.Sprintf("/reuse-cache-%d", rand.Int63n(1_000_000_000)),
	}
	runner.Docker.Volumes = []string{env.destination}

	t.Cleanup(func() {
		if shutdownable, ok := env.provider.(common.ManagedExecutorProvider); ok {
			shutdownable.Shutdown(context.Background(), nil)
		}

		client, err := docker.New(docker.Credentials{})
		require.NoError(t, err)
		defer client.Close()

		for _, vol := range env.volumes(client) {
			_ = client.VolumeRemove(context.Background(), vol, true)
		}
	})

	return env
}

// newBuildsDirEnv returns an environment where the builds directory is a
// volume, as in a runner configured with builds_dir = "/builds".
func newBuildsDirEnv(t *testing.T) *cacheReuseEnv {
	env := newCacheReuseEnv(t, 1)
	env.destination = ""
	env.runner.BuildsDir = "/builds"
	env.runner.Docker.Volumes = []string{"/builds"}

	return env
}

// volumes returns the names of the volumes that jobs of this test created.
func (e *cacheReuseEnv) volumes(client docker.Client) []string {
	e.t.Helper()
	found := map[string]struct{}{}

	if e.destination != "" {
		result, err := client.VolumeList(context.Background(), mobyclient.VolumeListOptions{
			Filters: mobyclient.Filters{}.Add("label", cacheDestinationLabel+"="+e.destination),
		})
		require.NoError(e.t, err)

		for _, vol := range result.Items {
			found[vol.Name] = struct{}{}
		}
	}

	e.mu.Lock()
	prefixes := make([]string, 0, len(e.volumeNames))
	for prefix := range e.volumeNames {
		prefixes = append(prefixes, prefix)
	}
	e.mu.Unlock()

	for _, prefix := range prefixes {
		result, err := client.VolumeList(context.Background(), mobyclient.VolumeListOptions{
			Filters: mobyclient.Filters{}.Add("name", prefix),
		})
		require.NoError(e.t, err)

		for _, vol := range result.Items {
			found[vol.Name] = struct{}{}
		}
	}

	names := make([]string, 0, len(found))
	for name := range found {
		names = append(names, name)
	}

	return names
}

func (e *cacheReuseEnv) listVolumes() []string {
	e.t.Helper()
	client, err := docker.New(docker.Credentials{})
	require.NoError(e.t, err)
	defer client.Close()

	return e.volumes(client)
}

// run executes one job of the test project. projectRunnerID is the number
// that GitLab Runner assigns to a build, which is the lowest number that no
// other running build of the same project holds anywhere on the runner.
func (e *cacheReuseEnv) run(jobID int64, projectRunnerID int, script string) (string, error) {
	job, err := common.GetRemoteSuccessfulBuild()
	if err != nil {
		return "", err
	}

	job.ID = jobID
	job.JobInfo.ProjectID = e.projectID
	job.Steps[0].Script = []string{script}
	job.Variables = append(job.Variables, spec.Variable{Key: "GIT_STRATEGY", Value: "none"})

	build := &common.Build{
		Job:              job,
		Runner:           e.runner,
		ProjectRunnerID:  projectRunnerID,
		ExecutorProvider: e.provider,
	}

	data, err := e.provider.Acquire(e.runner)
	if err != nil {
		return "", err
	}
	build.ExecutorData = data
	defer e.provider.Release(e.runner, data)

	output, err := buildtest.RunBuildReturningOutput(e.t, build)

	e.mu.Lock()
	if e.volumeNames == nil {
		e.volumeNames = map[string]struct{}{}
	}
	e.volumeNames[build.ProjectRealUniqueName()] = struct{}{}
	e.mu.Unlock()

	return output, err
}

// runSequence runs six jobs of the project one after another in one slot and
// counts the jobs that found data from an earlier job. Other jobs of the
// project run on other instances and hold the lower numbers, so the project
// runner ID of a job in this slot is different on most runs.
func (e *cacheReuseEnv) runSequence(firstJobID int64, script string) (hits, misses int) {
	e.t.Helper()
	projectRunnerIDs := []int{3, 0, 2, 1, 3, 0}

	for i, id := range projectRunnerIDs {
		output, err := e.run(firstJobID+int64(i), id, script)
		require.NoError(e.t, err)

		switch {
		case strings.Contains(output, "RESULT=MISS"):
			misses++
		case strings.Contains(output, "RESULT=HIT"):
			hits++
		}
	}

	return hits, misses
}

// Jobs of one project that run one after another in the same slot must find
// the cache volume of the previous job, even when the runner gives each of
// them a different project runner ID.
func TestSequentialJobsInSameSlotReuseCacheVolume(t *testing.T) {
	env := newCacheReuseEnv(t, 1)

	script := fmt.Sprintf(
		"if [ -f %[1]s/marker ]; then s=HIT; else s=MISS; fi; echo RESULT=$s; echo ok > %[1]s/marker",
		env.destination,
	)

	hits, misses := env.runSequence(1000, script)

	assert.Equal(t, 1, misses, "only the first job should miss the cache")
	assert.Equal(t, 5, hits, "every later job should hit the cache")
	assert.Len(t, env.listVolumes(), 1, "all jobs should share one cache volume")
}

// Jobs of one project that run at the same time on one instance use different
// slots, so they must not share a volume. Both jobs get the same project runner
// ID, so only the slot can keep their volumes apart.
func TestConcurrentJobsInOneInstanceUseSeparateVolumes(t *testing.T) {
	env := newCacheReuseEnv(t, 2)

	var wg sync.WaitGroup
	outputs := make([]string, 2)
	errs := make([]error, 2)
	for i := range outputs {
		script := fmt.Sprintf(
			"echo owner-%[1]d > %[2]s/marker; sleep 8; echo MARKER=$(cat %[2]s/marker)",
			i, env.destination,
		)

		wg.Add(1)
		go func() {
			defer wg.Done()
			outputs[i], errs[i] = env.run(int64(2000+i), 0, script)
		}()
	}
	wg.Wait()

	for i, output := range outputs {
		require.NoError(t, errs[i])
		assert.Contains(t, output, fmt.Sprintf("MARKER=owner-%d", i), "job %d saw another job's data", i)
	}
	assert.Len(t, env.listVolumes(), 2, "each concurrent job should use its own cache volume")
}

// With the builds directory on a volume, a job in the same slot finds the
// files that the previous job left in its project directory.
func TestSequentialJobsInSameSlotReuseBuildsDir(t *testing.T) {
	env := newBuildsDirEnv(t)

	script := `if [ -f "$CI_PROJECT_DIR/marker" ]; then s=HIT; else s=MISS; fi; ` +
		`echo RESULT=$s; echo ok > "$CI_PROJECT_DIR/marker"`

	hits, misses := env.runSequence(3000, script)

	assert.Equal(t, 1, misses, "only the first job should find an empty project directory")
	assert.Equal(t, 5, hits, "every later job should find the files of the previous job")
	assert.Len(t, env.listVolumes(), 1, "all jobs should share one builds volume")
}
