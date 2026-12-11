//go:build !integration

package docker

import (
	"context"
	"errors"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"gitlab.com/gitlab-org/gitlab-runner/common"
	"gitlab.com/gitlab-org/gitlab-runner/common/spec"
)

type fakeSlotData struct {
	slot int
}

func (f fakeSlotData) AcquisitionSlot() int {
	return f.slot
}

func newSlotTestBuild(projectRunnerID int, data common.ExecutorData) *common.Build {
	return &common.Build{
		Job: spec.Job{
			JobInfo: spec.JobInfo{ProjectID: 42},
		},
		Runner:          &common.RunnerConfig{RunnerCredentials: common.RunnerCredentials{Token: "token"}},
		ProjectRunnerID: projectRunnerID,
		ExecutorData:    data,
	}
}

func TestUseAcquisitionSlot_Names(t *testing.T) {
	tests := map[string]struct {
		data       common.ExecutorData
		wantChange bool
	}{
		"slot changes the names":                {data: fakeSlotData{slot: 1}, wantChange: true},
		"slot zero changes the names":           {data: fakeSlotData{slot: 0}, wantChange: true},
		"no acquisition keeps the names":        {data: fakeSlotData{slot: -1}},
		"executor data without slot keeps them": {data: struct{}{}},
		"no executor data keeps the names":      {data: nil},
	}

	for name, tt := range tests {
		t.Run(name, func(t *testing.T) {
			build := newSlotTestBuild(7, tt.data)
			volumeBefore := build.ProjectRealUniqueName()
			dirBefore := build.ProjectUniqueDir(true)

			useAcquisitionSlot(build)

			if tt.wantChange {
				assert.NotEqual(t, volumeBefore, build.ProjectRealUniqueName())
				assert.NotEqual(t, dirBefore, build.ProjectUniqueDir(true))
			} else {
				assert.Equal(t, volumeBefore, build.ProjectRealUniqueName())
				assert.Equal(t, dirBefore, build.ProjectUniqueDir(true))
			}
		})
	}
}

func TestUseAcquisitionSlot_ConcurrentIDUnchanged(t *testing.T) {
	build := newSlotTestBuild(7, fakeSlotData{slot: 1})
	build.GetAllVariables()

	useAcquisitionSlot(build)

	assert.Equal(t, 7, build.ProjectRunnerID)
	assert.Equal(t, "7", build.GetAllVariables().Value("CI_CONCURRENT_PROJECT_ID"))
}

func TestUseAcquisitionSlot_StableNames(t *testing.T) {
	first := newSlotTestBuild(3, fakeSlotData{slot: 0})
	second := newSlotTestBuild(11, fakeSlotData{slot: 0})
	otherSlot := newSlotTestBuild(3, fakeSlotData{slot: 1})
	otherProject := newSlotTestBuild(3, fakeSlotData{slot: 0})
	otherProject.JobInfo.ProjectID = 43

	useAcquisitionSlot(first)
	useAcquisitionSlot(second)
	useAcquisitionSlot(otherSlot)
	useAcquisitionSlot(otherProject)

	assert.Equal(t, first.ProjectRealUniqueName(), second.ProjectRealUniqueName())
	assert.Equal(t, first.ProjectUniqueDir(true), second.ProjectUniqueDir(true))
	assert.NotEqual(t, first.ProjectRealUniqueName(), otherSlot.ProjectRealUniqueName())
	assert.NotEqual(t, first.ProjectUniqueDir(true), otherSlot.ProjectUniqueDir(true))
	assert.NotEqual(t, first.ProjectRealUniqueName(), otherProject.ProjectRealUniqueName())
	assert.NotEqual(t, first.ProjectUniqueDir(true), otherProject.ProjectUniqueDir(true))
}

func TestUseAcquisitionSlot_BuildDir(t *testing.T) {
	build := newSlotTestBuild(9, fakeSlotData{slot: 2})
	build.GetAllVariables()

	useAcquisitionSlot(build)
	require.NoError(t, build.StartBuild("/builds", "/cache", false, true, false))

	root := path.Join("/builds", build.Runner.ShortDescription())
	assert.True(t, strings.HasPrefix(build.BuildDir, path.Join(root, "2")+"/"), build.BuildDir)
	assert.False(t, strings.HasPrefix(build.BuildDir, path.Join(root, "9")+"/"), build.BuildDir)
	assert.Equal(t, build.BuildDir, build.GetAllVariables().Value("CI_PROJECT_DIR"))
}

func TestPrepare_UsesAcquisitionSlot(t *testing.T) {
	errStop := errors.New("stop after the slot is applied")

	var volumeAtConnect string
	e := &executor{
		dockerConnector: func(_ context.Context, options common.ExecutorPrepareOptions, _ *executor) error {
			volumeAtConnect = options.Build.ProjectRealUniqueName()
			return errStop
		},
	}

	cfg := &common.RunnerConfig{RunnerSettings: common.RunnerSettings{Docker: &common.DockerConfig{}}}
	build := newSlotTestBuild(9, fakeSlotData{slot: 2})
	build.Runner = cfg
	withoutSlot := newSlotTestBuild(9, nil)
	withoutSlot.Runner = cfg
	sameSlotOtherID := newSlotTestBuild(4, fakeSlotData{slot: 2})
	sameSlotOtherID.Runner = cfg
	useAcquisitionSlot(sameSlotOtherID)

	err := e.Prepare(common.ExecutorPrepareOptions{Config: cfg, Build: build, Context: t.Context()})

	require.ErrorIs(t, err, errStop)
	assert.NotEqual(t, withoutSlot.ProjectRealUniqueName(), volumeAtConnect)
	assert.Equal(t, sameSlotOtherID.ProjectRealUniqueName(), volumeAtConnect)
}
