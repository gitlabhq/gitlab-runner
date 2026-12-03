//go:build !integration

package executors

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"gitlab.com/gitlab-org/gitlab-runner/common"
)

func TestAbstractExecutor_SetContext(t *testing.T) {
	e := &AbstractExecutor{}

	prepareCtx, prepareCancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer prepareCancel()

	e.PrepareConfiguration(common.ExecutorPrepareOptions{
		Config:  &common.RunnerConfig{},
		Context: prepareCtx,
	})

	assert.Equal(t, prepareCtx, e.Context)
	assert.Equal(t, prepareCtx, e.GetContext())

	jobCtx := t.Context()
	e.SetContext(jobCtx)

	assert.Equal(t, jobCtx, e.Context)
	assert.Equal(t, jobCtx, e.GetContext())
}
