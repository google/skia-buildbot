// Copyright 2016 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package tryjobs

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"sync"
	"testing"
	"time"

	"cloud.google.com/go/pubsub"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
	buildbucketpb "go.chromium.org/luci/buildbucket/proto"
	"go.skia.org/infra/go/deepequal/assertdeep"
	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/git/repograph"
	"go.skia.org/infra/go/mockhttpclient"
	pubsub_mocks "go.skia.org/infra/go/pubsub/mocks"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/go/vcsinfo"
	cacher_mocks "go.skia.org/infra/task_scheduler/go/cacher/mocks"
	"go.skia.org/infra/task_scheduler/go/db"
	"go.skia.org/infra/task_scheduler/go/job_creation/buildbucket_taskbackend"
	tcc_testutils "go.skia.org/infra/task_scheduler/go/task_cfg_cache/testutils"
	"go.skia.org/infra/task_scheduler/go/types"
	"google.golang.org/protobuf/proto"
)

var distantFutureTime = time.Date(3000, time.January, 1, 0, 0, 0, 0, time.UTC)

func assertActiveTryJob(t *testing.T, trybots *TryJobIntegrator, j *types.Job) {
	active, err := trybots.getActiveTryJobs(context.Background())
	require.NoError(t, err)
	expect := []*types.Job{}
	if j != nil {
		expect = append(expect, j)
	}
	assertdeep.Equal(t, expect, active)
}

func assertNoActiveTryJobs(t *testing.T, trybots *TryJobIntegrator) {
	assertActiveTryJob(t, trybots, nil)
}

// Verify that updateJobs sends heartbeats for unfinished try Jobs and
// success/failure for finished Jobs.
func TestUpdateJob_NoJobs_NoAction(t *testing.T) {
	ctx, trybots, mock, _, _ := setup(t)

	assertNoActiveTryJobs(t, trybots)
	require.NoError(t, trybots.updateJobs(ctx))
	require.True(t, mock.Empty(), mock.List())
}

func TestUpdateJobsV2_OneUnfinished_SendsPubSub(t *testing.T) {
	ctx, trybots, _, _, topic := setup(t)

	// Create the Job.
	j1 := tryjobV2(ctx)
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j1}))
	trybots.jCache.AddJobs([]*types.Job{j1})

	// Mock the pubsub message.
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j1.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j1, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)

	// Run updateJobs, assert that we sent the message.
	require.NoError(t, trybots.updateJobs(ctx))
	assertActiveTryJob(t, trybots, j1)
	topic.AssertExpectations(t)
	result.AssertExpectations(t)
}

func TestUpdateJobsV2_FinishedJob_SendSuccess(t *testing.T) {
	ctx, trybots, _, mockBB, topic := setup(t)

	j1 := tryjobV2(ctx)
	j1.Status = types.JOB_STATUS_SUCCESS
	j1.Finished = ts
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j1}))
	trybots.jCache.AddJobs([]*types.Job{j1})
	require.NotEmpty(t, j1.BuildbucketToken)

	// Mock the UpdateBuild call.
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j1.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_SUCCESS,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j1, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j1.BuildbucketToken).Return(nil)

	// Mock the pubsub message.
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j1.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j1, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)

	// Check the result.
	require.NoError(t, trybots.updateJobs(ctx))
	mockBB.AssertExpectations(t)
	assertNoActiveTryJobs(t, trybots)
	j1, err = trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Empty(t, j1.BuildbucketLeaseKey)
	require.Empty(t, j1.BuildbucketToken)
}

func TestUpdateJobsV2_FailedJob_SendFailure(t *testing.T) {
	ctx, trybots, _, mockBB, topic := setup(t)

	j1 := tryjobV2(ctx)
	j1.Status = types.JOB_STATUS_FAILURE
	j1.Finished = ts
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j1}))
	trybots.jCache.AddJobs([]*types.Job{j1})
	require.NotEmpty(t, j1.BuildbucketToken)

	// Mock the UpdateBuild call.
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j1.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_FAILURE,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j1, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j1.BuildbucketToken).Return(nil)

	// Mock the pubsub message.
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j1.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j1, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)

	// Check the result.
	require.NoError(t, trybots.updateJobs(ctx))
	mockBB.AssertExpectations(t)
	assertNoActiveTryJobs(t, trybots)
	j1, err = trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Empty(t, j1.BuildbucketLeaseKey)
	require.Empty(t, j1.BuildbucketToken)
}

func TestUpdateJobsV2_CancelJob_CallCancelBuild(t *testing.T) {
	ctx, trybots, _, mockBB, topic := setup(t)

	j1 := tryjobV2(ctx)
	j1.Status = types.JOB_STATUS_CANCELED
	j1.StatusDetails = "job is canceled"
	j1.Finished = ts
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j1}))
	trybots.jCache.AddJobs([]*types.Job{j1})
	require.NotEmpty(t, j1.BuildbucketToken)
	mockBB.On("CancelBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.StatusDetails).Return(nil, nil)

	// Mock the pubsub message.
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j1.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j1, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)

	// Check the result.
	require.NoError(t, trybots.updateJobs(ctx))
	mockBB.AssertExpectations(t)
	assertNoActiveTryJobs(t, trybots)
	j1, err = trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Empty(t, j1.BuildbucketLeaseKey)
	require.Empty(t, j1.BuildbucketToken)
}

func TestUpdateJobsV2_ManyInProgress_MultiplePubSubMessages(t *testing.T) {
	ctx, trybots, _, _, topic := setup(t)

	// Create the Jobs.
	var jobs []*types.Job
	for i := 0; i < 27; i++ { // Arbitrary number of jobs.
		job := tryjobV2(ctx)
		job.BuildbucketBuildId = int64(i) // Easier to debug.
		jobs = append(jobs, job)
	}
	require.NoError(t, trybots.db.PutJobs(ctx, jobs))
	trybots.jCache.AddJobs(jobs)

	// Mock the pubsub messages.
	allMocks := []*mock.Mock{&topic.Mock}
	for _, job := range jobs {
		update := &buildbucketpb.BuildTaskUpdate{
			BuildId: strconv.FormatInt(job.BuildbucketBuildId, 10),
			Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, job, trybots.buildbucketTarget, trybots.host),
		}
		b, err := proto.Marshal(update)
		require.NoError(t, err)
		result := &pubsub_mocks.PublishResult{}
		result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
		topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)
		allMocks = append(allMocks, &result.Mock)
	}

	// Call updateJobs, assert that we sent the messages.
	require.NoError(t, trybots.updateJobs(ctx))
	for _, mock := range allMocks {
		mock.AssertExpectations(t)
	}
}

func TestGetRevision(t *testing.T) {
	ctx, trybots, mock, _, _ := setup(t)

	// Get the (only) commit from the repo.
	r, err := trybots.getRepo(repoUrl)
	require.NoError(t, err)
	c := r.Get(git.MainBranch).Hash

	// Fake response from Gerrit.
	ci := &gerrit.ChangeInfo{
		Branch: git.MainBranch,
	}
	serialized := []byte(testutils.MarshalJSON(t, ci))
	// Gerrit API prepends garbage to prevent XSS.
	serialized = append([]byte("abcd\n"), serialized...)
	url := fmt.Sprintf("%s/a/changes/%d/detail?o=ALL_REVISIONS&o=SUBMITTABLE", fakeGerritUrl, gerritIssue)
	mock.Mock(url, mockhttpclient.MockGetDialogue(serialized))

	got, err := trybots.getRevision(ctx, r, gerritIssue)
	require.NoError(t, err)
	require.Equal(t, c, got)
}

func TestJobStartedV2_Success(t *testing.T) {
	ctx, trybots, _, mockBB, _ := setup(t)

	j := tryjobV2(ctx)

	mockBB.On("StartBuild", testutils.AnyContext, j.BuildbucketBuildId, j.Id, j.BuildbucketToken).Return(bbFakeUpdateToken, nil)
	bbToken, err := trybots.jobStarted(ctx, j)
	require.NoError(t, err)
	require.Equal(t, bbFakeUpdateToken, bbToken)
	mockBB.AssertExpectations(t)
}

func TestJobStartedV2_Failure(t *testing.T) {
	ctx, trybots, _, mockBB, _ := setup(t)

	j := tryjobV2(ctx)

	mockBB.On("StartBuild", testutils.AnyContext, j.BuildbucketBuildId, j.Id, j.BuildbucketToken).Return("", errors.New("failed"))
	bbToken, err := trybots.jobStarted(ctx, j)
	require.ErrorContains(t, err, "failed")
	require.Empty(t, bbToken)
	mockBB.AssertExpectations(t)
}

func TestJobFinishedV2_JobSucceeded_UpdateSucceeds(t *testing.T) {
	ctx, trybots, _, mockBB, topic := setup(t)

	j := tryjobV2(ctx)
	now := time.Date(2021, time.April, 27, 0, 0, 0, 0, time.UTC)
	j.Status = types.JOB_STATUS_SUCCESS
	j.Finished = now
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j}))
	trybots.jCache.AddJobs([]*types.Job{j})

	// Mock the UpdateBuild call.
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_SUCCESS,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(nil)

	// Mock the pubsub message.
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)

	// Check the result.
	require.NoError(t, trybots.jobFinished(ctx, j))
	mockBB.AssertExpectations(t)
}

func TestJobFinishedV2_JobSucceeded_UpdateFails(t *testing.T) {
	ctx, trybots, _, mockBB, _ := setup(t)

	j := tryjobV2(ctx)
	now := time.Date(2021, time.April, 27, 0, 0, 0, 0, time.UTC)
	j.Status = types.JOB_STATUS_SUCCESS
	j.Finished = now
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j}))
	trybots.jCache.AddJobs([]*types.Job{j})
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_SUCCESS,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(errors.New("failed"))
	require.ErrorContains(t, trybots.jobFinished(ctx, j), "failed")
	mockBB.AssertExpectations(t)
}

func TestJobFinishedV2_JobFailed_UpdateSucceeds(t *testing.T) {
	ctx, trybots, _, mockBB, topic := setup(t)

	j := tryjobV2(ctx)
	now := time.Date(2021, time.April, 27, 0, 0, 0, 0, time.UTC)
	j.Status = types.JOB_STATUS_FAILURE
	j.Finished = now
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j}))
	trybots.jCache.AddJobs([]*types.Job{j})

	// Mock the UpdateBuild call.
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_FAILURE,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(nil)

	// Mock the pubsub message.
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)

	// Check the result.
	require.NoError(t, trybots.jobFinished(ctx, j))
	mockBB.AssertExpectations(t)
}

func TestJobFinishedV2_JobFailed_UpdateFails(t *testing.T) {
	ctx, trybots, _, mockBB, _ := setup(t)

	j := tryjobV2(ctx)
	now := time.Date(2021, time.April, 27, 0, 0, 0, 0, time.UTC)
	j.Status = types.JOB_STATUS_FAILURE
	j.Finished = now
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j}))
	trybots.jCache.AddJobs([]*types.Job{j})
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_FAILURE,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(errors.New("failed"))
	require.ErrorContains(t, trybots.jobFinished(ctx, j), "failed")
	mockBB.AssertExpectations(t)
}

func TestJobFinishedV2_JobMishap_UpdateSucceeds(t *testing.T) {
	ctx, trybots, _, mockBB, topic := setup(t)

	j := tryjobV2(ctx)
	now := time.Date(2021, time.April, 27, 0, 0, 0, 0, time.UTC)
	j.Status = types.JOB_STATUS_MISHAP
	j.Finished = now
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j}))
	trybots.jCache.AddJobs([]*types.Job{j})

	// Mock the UpdateBuild call.
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_INFRA_FAILURE,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(nil)

	// Mock the pubsub message.
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil)
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result)

	// Check the result.
	require.NoError(t, trybots.jobFinished(ctx, j))
	mockBB.AssertExpectations(t)
}

func TestJobFinishedV2_JobMishap_UpdateFails(t *testing.T) {
	ctx, trybots, _, mockBB, _ := setup(t)

	j := tryjobV2(ctx)
	now := time.Date(2021, time.April, 27, 0, 0, 0, 0, time.UTC)
	j.Status = types.JOB_STATUS_MISHAP
	j.Finished = now
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j}))
	trybots.jCache.AddJobs([]*types.Job{j})
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_INFRA_FAILURE,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(errors.New("failed"))
	require.ErrorContains(t, trybots.jobFinished(ctx, j), "failed")
	mockBB.AssertExpectations(t)
}

func TestJobFinishedV2_BuildAlreadyDone_NoError(t *testing.T) {
	ctx, trybots, _, mockBB, _ := setup(t)

	j := tryjobV2(ctx)
	now := time.Date(2021, time.April, 27, 0, 0, 0, 0, time.UTC)
	j.Status = types.JOB_STATUS_MISHAP
	j.Finished = now
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j}))
	trybots.jCache.AddJobs([]*types.Job{j})
	mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_INFRA_FAILURE,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(errors.New(buildAlreadyFinishedErr))
	require.NoError(t, trybots.jobFinished(ctx, j))
	mockBB.AssertExpectations(t)
}

type addedJobs map[string]*types.Job

func (aj addedJobs) getAddedJob(ctx context.Context, t *testing.T, d db.JobReader) *types.Job {
	allJobs, err := d.GetJobsFromDateRange(ctx, time.Time{}, distantFutureTime, "")
	require.NoError(t, err)
	for _, job := range allJobs {
		if _, ok := aj[job.Id]; !ok {
			aj[job.Id] = job
			return job
		}
	}
	return nil
}

func putRequestedTryJob(t *testing.T, ctx context.Context, trybots *TryJobIntegrator, name string, buildID int64, revision string) *types.Job {
	t.Helper()
	j := tryjobV2(ctx)
	j.Name = name
	j.BuildbucketBuildId = buildID
	j.Revision = revision
	j.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j))
	return j
}

func TestStartJobV2_NormalJob_Succeeds(t *testing.T) {
	ctx, trybots, mock, mockBB, _ := setup(t)

	j1 := tryjobV2(ctx)
	j1.Revision = "" // No revision is set initially; it's derived when started.
	j1.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j1))
	oldToken := j1.BuildbucketToken
	mockGetChangeInfo(t, mock, gerritIssue, patchProject, git.MainBranch)
	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil)
	require.NoError(t, trybots.startJob(ctx, j1))
	j1, err := trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Equal(t, commit2.Hash, j1.Revision)
	require.Equal(t, types.JOB_STATUS_IN_PROGRESS, j1.Status)
	// Start token is exchanged for an update token.
	require.NotEmpty(t, j1.BuildbucketToken)
	require.NotEqual(t, oldToken, j1.BuildbucketToken)
	mockBB.AssertExpectations(t)
}

func TestStartJobV2_RevisionAlreadySet_Succeeds(t *testing.T) {
	ctx, trybots, mock, mockBB, _ := setup(t)

	j1 := tryjobV2(ctx)
	// Set revision to a different value; ensure we don't override.
	j1.Revision = commit1.Hash
	j1.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j1))
	oldToken := j1.BuildbucketToken
	mockGetChangeInfo(t, mock, gerritIssue, patchProject, git.MainBranch)
	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil)
	require.NoError(t, trybots.startJob(ctx, j1))
	j1, err := trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Equal(t, commit1.Hash, j1.Revision)
	require.Equal(t, types.JOB_STATUS_IN_PROGRESS, j1.Status)
	// Start token is exchanged for an update token.
	require.NotEmpty(t, j1.BuildbucketToken)
	require.NotEqual(t, oldToken, j1.BuildbucketToken)
	require.True(t, j1.Valid())
	mockBB.AssertExpectations(t)
}

func TestStartJobV2_NormalJob_Failed(t *testing.T) {
	ctx, trybots, mock, mockBB, _ := setup(t)

	j1 := tryjobV2(ctx)
	j1.Revision = "" // No revision is set initially; it's derived when started.
	j1.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j1))
	oldToken := j1.BuildbucketToken
	mockGetChangeInfo(t, mock, gerritIssue, patchProject, git.MainBranch)
	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return("", errors.New("can't start this build"))
	err := trybots.startJob(ctx, j1)
	require.ErrorContains(t, err, "can't start this build")
	require.ErrorContains(t, err, "failed to send job-started notification")
	j1, err = trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Empty(t, j1.Revision)
	require.Equal(t, types.JOB_STATUS_REQUESTED, j1.Status)
	require.NotEmpty(t, j1.BuildbucketToken)
	require.Equal(t, oldToken, j1.BuildbucketToken)
	mockBB.AssertExpectations(t)
}

func TestStartJobV2_InvalidJobSpec_Failed(t *testing.T) {
	ctx, trybots, mock, mockBB, _ := setup(t)

	j1 := tryjobV2(ctx)
	j1.Name = "bogus-job"
	j1.Revision = "" // No revision is set initially; it's derived when started.
	j1.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j1))
	mockGetChangeInfo(t, mock, gerritIssue, patchProject, git.MainBranch)
	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil)
	err := trybots.startJob(ctx, j1)
	require.ErrorContains(t, err, "no such job: bogus-job")
	j1, err = trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Equal(t, commit2.Hash, j1.Revision)
	require.Equal(t, types.JOB_STATUS_MISHAP, j1.Status)
	require.Equal(t, bbFakeUpdateToken, j1.BuildbucketToken)
	require.True(t, j1.Valid())
	require.Contains(t, j1.StatusDetails, "Failed to start Job: no such job: bogus-job")
	require.NotEmpty(t, j1.Finished)
	mockBB.AssertExpectations(t)
}

func changeInfoDialogue(t *testing.T, id int, project, branch string) (string, mockhttpclient.MockDialogue) {
	t.Helper()
	ci := &gerrit.ChangeInfo{
		Id:      strconv.Itoa(id),
		Project: project,
		Branch:  branch,
	}
	issueBytes, err := json.Marshal(ci)
	require.NoError(t, err)
	issueBytes = append([]byte("XSS\n"), issueBytes...)
	url := fmt.Sprintf("%s/a%s", fakeGerritUrl, fmt.Sprintf(gerrit.URLTmplChange, ci.Id))
	return url, mockhttpclient.MockGetDialogue(issueBytes)
}

func mockGetChangeInfo(t *testing.T, mock *mockhttpclient.URLMock, id int, project, branch string) {
	url, dialogue := changeInfoDialogue(t, id, project, branch)
	mock.Mock(url, dialogue)
}

func mockGetChangeInfoOnce(t *testing.T, mock *mockhttpclient.URLMock, id int, project, branch string) {
	url, dialogue := changeInfoDialogue(t, id, project, branch)
	mock.MockOnce(url, dialogue)
}

func TestRetryV2(t *testing.T) {
	ctx, trybots, mock, mockBB, _ := setup(t)

	mockGetChangeInfo(t, mock, gerritIssue, patchProject, git.MainBranch)

	// Insert one try job.
	j1 := tryjobV2(ctx)
	j1.Revision = "" // No revision is set initially; it's derived when started.
	j1.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j1))
	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil)
	require.NoError(t, trybots.startJob(ctx, j1))
	mockBB.AssertExpectations(t)

	// Obtain a second try job, ensure that it gets IsForce = true.
	j2 := tryjobV2(ctx)
	j2.Revision = "" // No revision is set initially; it's derived when started.
	j2.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j2))
	mockBB.On("StartBuild", testutils.AnyContext, j2.BuildbucketBuildId, j2.Id, j2.BuildbucketToken).Return(bbFakeUpdateToken, nil)
	require.NoError(t, trybots.startJob(ctx, j2))
	j2, err := trybots.db.GetJobById(ctx, j2.Id)
	require.NoError(t, err)
	require.Equal(t, commit2.Hash, j2.Revision)
	require.Equal(t, types.JOB_STATUS_IN_PROGRESS, j2.Status)
	// Start token is exchanged for an update token.
	require.NotEmpty(t, j2.BuildbucketToken)
	require.True(t, j2.IsForce)
	require.True(t, j2.Valid())
	mockBB.AssertExpectations(t)
}

func TestStartJob_PinsRevisionParallelFanoutAndEvictsAfterBatch(t *testing.T) {
	baseCtx, trybots, urlMock, mockBB, _, startReactive := setupWithModifiedJobs(t)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	mainBranch := &git.Branch{
		Name: git.MainBranch,
		Head: commit2.Hash,
	}
	repoImpl := repograph.NewMemCacheRepoImpl(map[string]*vcsinfo.LongCommit{
		commit1.Hash: commit1,
		commit2.Hash: commit2,
	}, []*git.Branch{mainBranch})
	repo, err := repograph.NewWithRepoImpl(ctx, repoImpl)
	require.NoError(t, err)
	trybots.rm[repoUrl] = repo

	commit3 := &vcsinfo.LongCommit{
		ShortCommit: &vcsinfo.ShortCommit{
			Hash:    "789ghi",
			Author:  "me@google.com",
			Subject: "third commit",
		},
		Branches: map[string]bool{
			git.MainBranch: true,
		},
		Parents: []string{commit2.Hash},
	}
	repoState3 := types.RepoState{
		Patch:    gerritPatch,
		Repo:     repoUrl,
		Revision: commit3.Hash,
	}

	// One Gerrit call for the entire first batch (j1..j4).
	mockGetChangeInfoOnce(t, urlMock, gerritIssue, patchProject, git.MainBranch)

	syncEntered := make(chan struct{}, 4)
	releaseSync := make(chan struct{})
	chr := &cacher_mocks.Cacher{}
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState2).Run(func(mock.Arguments) {
		syncEntered <- struct{}{}
		<-releaseSync
	}).Return(tcc_testutils.TasksCfg2, nil)
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState3).Return(tcc_testutils.TasksCfg2, nil).Once()
	trybots.chr = chr

	startReactive(ctx)

	wave1Started := make(chan string, 3)
	releaseWave1 := make(chan struct{})
	j1 := tryjobV2(ctx)
	j1.Name = tcc_testutils.BuildTaskName
	j1.BuildbucketBuildId = 101
	j1.Revision = ""
	j1.Status = types.JOB_STATUS_REQUESTED
	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, mock.Anything, j1.BuildbucketToken).Run(func(mock.Arguments) {
		wave1Started <- j1.Name
		<-releaseWave1
	}).Return(bbFakeUpdateToken, nil).Once()
	require.NoError(t, trybots.db.PutJob(ctx, j1))
	<-syncEntered

	// Advance main to commit3 while j1 is syncing, then insert j2 and j3.
	repoImpl.Commits[commit3.Hash] = commit3
	repoImpl.BranchList = []*git.Branch{{
		Name: git.MainBranch,
		Head: commit3.Hash,
	}}
	require.NoError(t, repo.Update(ctx))
	require.Equal(t, commit3.Hash, repo.Get(git.MainBranch).Hash)

	j2 := tryjobV2(ctx)
	j2.Name = tcc_testutils.TestTaskName
	j2.BuildbucketBuildId = 102
	j2.Revision = ""
	j2.Status = types.JOB_STATUS_REQUESTED
	j3 := tryjobV2(ctx)
	j3.Name = tcc_testutils.PerfTaskName
	j3.BuildbucketBuildId = 103
	j3.Revision = ""
	j3.Status = types.JOB_STATUS_REQUESTED
	for _, j := range []*types.Job{j2, j3} {
		name := j.Name
		mockBB.On("StartBuild", testutils.AnyContext, j.BuildbucketBuildId, mock.Anything, j.BuildbucketToken).Run(func(mock.Arguments) {
			wave1Started <- name
			<-releaseWave1
		}).Return(bbFakeUpdateToken, nil).Once()
	}
	require.NoError(t, trybots.db.PutJobs(ctx, []*types.Job{j2, j3}))

	// Wait until j2 and j3 have resolved the pinned revision and entered sync.
	<-syncEntered
	<-syncEntered
	close(releaseSync)

	// All three distinct jobs must enter StartBuild concurrently.
	for i := 0; i < 3; i++ {
		select {
		case <-wave1Started:
		case <-time.After(5 * time.Second):
			t.Fatalf("timed out waiting for parallel StartBuild %d/3", i+1)
		}
	}

	// Insert j4 (same name as j1) while wave 1 is still in StartBuild; it
	// must reuse the pinned commit2 and wait on j1's name lock for IsForce.
	j4 := tryjobV2(ctx)
	j4.Name = tcc_testutils.BuildTaskName
	j4.BuildbucketBuildId = 104
	j4.Revision = ""
	j4.Status = types.JOB_STATUS_REQUESTED
	mockBB.On("StartBuild", testutils.AnyContext, j4.BuildbucketBuildId, mock.Anything, j4.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()
	require.NoError(t, trybots.db.PutJob(ctx, j4))
	<-syncEntered
	close(releaseWave1)

	for _, j := range []*types.Job{j1, j2, j3, j4} {
		require.Eventually(t, func() bool {
			got, err := trybots.db.GetJobById(ctx, j.Id)
			return err == nil && got.Status == types.JOB_STATUS_IN_PROGRESS
		}, 5*time.Second, 10*time.Millisecond)
		got, err := trybots.db.GetJobById(ctx, j.Id)
		require.NoError(t, err)
		require.Equal(t, commit2.Hash, got.Revision)
		require.Equal(t, bbFakeUpdateToken, got.BuildbucketToken)
	}
	gotJ4, err := trybots.db.GetJobById(ctx, j4.Id)
	require.NoError(t, err)
	require.True(t, gotJ4.IsForce)

	// Once all wave-1 goroutines finish, the pin is evicted so a later retry picks up commit3.
	for _, j := range []*types.Job{j1, j2, j3, j4} {
		require.Eventually(t, func() bool {
			_, inFlight := trybots.starting.Load(j.Id)
			return !inFlight
		}, 5*time.Second, 10*time.Millisecond)
	}

	mockGetChangeInfoOnce(t, urlMock, gerritIssue, patchProject, git.MainBranch)
	j5 := tryjobV2(ctx)
	j5.Name = tcc_testutils.BuildTaskName
	j5.BuildbucketBuildId = 105
	j5.Revision = ""
	j5.Status = types.JOB_STATUS_REQUESTED
	mockBB.On("StartBuild", testutils.AnyContext, j5.BuildbucketBuildId, mock.Anything, j5.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()
	require.NoError(t, trybots.db.PutJob(ctx, j5))
	require.Eventually(t, func() bool {
		got, err := trybots.db.GetJobById(ctx, j5.Id)
		return err == nil && got.Status == types.JOB_STATUS_IN_PROGRESS
	}, 5*time.Second, 10*time.Millisecond)
	gotJ5, err := trybots.db.GetJobById(ctx, j5.Id)
	require.NoError(t, err)
	require.Equal(t, commit3.Hash, gotJ5.Revision)
	require.False(t, gotJ5.IsForce)

	require.True(t, urlMock.Empty(), urlMock.List())
	chr.AssertExpectations(t)
	mockBB.AssertExpectations(t)
}

func TestStartJob_DuplicateJobNameSetsIsForce(t *testing.T) {
	ctx, trybots, urlMock, mockBB, _ := setup(t)

	mockGetChangeInfoOnce(t, urlMock, gerritIssue, patchProject, git.MainBranch)
	syncEntered := make(chan struct{}, 2)
	releaseSync := make(chan struct{})
	chr := &cacher_mocks.Cacher{}
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState2).Run(func(mock.Arguments) {
		syncEntered <- struct{}{}
		<-releaseSync
	}).Return(tcc_testutils.TasksCfg1, nil)
	trybots.chr = chr

	j1 := putRequestedTryJob(t, ctx, trybots, tcc_testutils.BuildTaskName, 201, "")
	j2 := putRequestedTryJob(t, ctx, trybots, tcc_testutils.BuildTaskName, 202, "")

	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()
	mockBB.On("StartBuild", testutils.AnyContext, j2.BuildbucketBuildId, j2.Id, j2.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()

	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		require.NoError(t, trybots.startJob(ctx, j1))
	}()
	<-syncEntered
	go func() {
		defer wg.Done()
		require.NoError(t, trybots.startJob(ctx, j2))
	}()
	<-syncEntered
	close(releaseSync)
	wg.Wait()

	got1, err := trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	got2, err := trybots.db.GetJobById(ctx, j2.Id)
	require.NoError(t, err)
	require.Equal(t, commit2.Hash, got1.Revision)
	require.Equal(t, commit2.Hash, got2.Revision)
	require.NotEqual(t, got1.IsForce, got2.IsForce)

	require.True(t, urlMock.Empty(), urlMock.List())
	chr.AssertExpectations(t)
	mockBB.AssertExpectations(t)
}

func TestStartJob_ExplicitRevisionPreserved(t *testing.T) {
	baseCtx, trybots, urlMock, mockBB, _, startReactive := setupWithModifiedJobs(t)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	// Only j2 (Revision == "") should query Gerrit.
	mockGetChangeInfoOnce(t, urlMock, gerritIssue, patchProject, git.MainBranch)
	chr := &cacher_mocks.Cacher{}
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState1).Return(tcc_testutils.TasksCfg1, nil).Once()
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState2).Return(tcc_testutils.TasksCfg1, nil).Once()
	trybots.chr = chr

	j1 := putRequestedTryJob(t, ctx, trybots, tcc_testutils.BuildTaskName, 301, commit1.Hash)
	j2 := putRequestedTryJob(t, ctx, trybots, tcc_testutils.TestTaskName, 302, "")

	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()
	mockBB.On("StartBuild", testutils.AnyContext, j2.BuildbucketBuildId, j2.Id, j2.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()

	startReactive(ctx)

	require.Eventually(t, func() bool {
		g1, err1 := trybots.db.GetJobById(ctx, j1.Id)
		g2, err2 := trybots.db.GetJobById(ctx, j2.Id)
		return err1 == nil && err2 == nil && g1.Status == types.JOB_STATUS_IN_PROGRESS && g2.Status == types.JOB_STATUS_IN_PROGRESS
	}, 5*time.Second, 10*time.Millisecond)

	got1, err := trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Equal(t, commit1.Hash, got1.Revision)
	require.False(t, got1.IsForce)
	got2, err := trybots.db.GetJobById(ctx, j2.Id)
	require.NoError(t, err)
	require.Equal(t, commit2.Hash, got2.Revision)
	require.False(t, got2.IsForce)

	require.True(t, urlMock.Empty(), urlMock.List())
	chr.AssertExpectations(t)
	mockBB.AssertExpectations(t)
}

func TestStartJob_InvalidIssueMarksMishapWithoutGerritOrSync(t *testing.T) {
	ctx, trybots, urlMock, mockBB, _ := setup(t)
	chr := &cacher_mocks.Cacher{}
	trybots.chr = chr

	j1 := tryjobV2(ctx)
	j1.Name = tcc_testutils.BuildTaskName
	j1.BuildbucketBuildId = 451
	j1.Issue = "not-a-number"
	j1.Revision = ""
	j1.Status = types.JOB_STATUS_REQUESTED
	require.NoError(t, trybots.db.PutJob(ctx, j1))

	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()

	err := trybots.startJob(ctx, j1)
	require.ErrorContains(t, err, "not-a-number")

	got, err := trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Empty(t, got.Revision)
	require.Equal(t, types.JOB_STATUS_MISHAP, got.Status)
	require.Contains(t, got.StatusDetails, "invalid syntax")

	require.True(t, urlMock.Empty(), urlMock.List())
	chr.AssertNotCalled(t, "GetOrCacheRepoState", mock.Anything, mock.Anything)
	mockBB.AssertExpectations(t)
}

func TestStartJob_CacherErrorMarksMishapAndAllowsNextRetry(t *testing.T) {
	ctx, trybots, urlMock, mockBB, _ := setup(t)

	mockGetChangeInfoOnce(t, urlMock, gerritIssue, patchProject, git.MainBranch)
	mockGetChangeInfoOnce(t, urlMock, gerritIssue, patchProject, git.MainBranch)
	chr := &cacher_mocks.Cacher{}
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState2).Return(nil, errors.New("transient CAS error")).Once()
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState2).Return(tcc_testutils.TasksCfg1, nil).Once()
	trybots.chr = chr

	j1 := putRequestedTryJob(t, ctx, trybots, tcc_testutils.BuildTaskName, 501, "")
	j2 := putRequestedTryJob(t, ctx, trybots, tcc_testutils.TestTaskName, 502, "")

	mockBB.On("StartBuild", testutils.AnyContext, j1.BuildbucketBuildId, j1.Id, j1.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()
	mockBB.On("StartBuild", testutils.AnyContext, j2.BuildbucketBuildId, j2.Id, j2.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()

	require.ErrorContains(t, trybots.startJob(ctx, j1), "transient CAS error")
	require.NoError(t, trybots.startJob(ctx, j2))

	got1, err := trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Equal(t, types.JOB_STATUS_MISHAP, got1.Status)
	require.Contains(t, got1.StatusDetails, "transient CAS error")

	got2, err := trybots.db.GetJobById(ctx, j2.Id)
	require.NoError(t, err)
	require.Equal(t, types.JOB_STATUS_IN_PROGRESS, got2.Status)
	require.Equal(t, commit2.Hash, got2.Revision)

	require.True(t, urlMock.Empty(), urlMock.List())
	chr.AssertExpectations(t)
	mockBB.AssertExpectations(t)
}

func TestStartJob_StartBuildErrorsIsolatedPerJob(t *testing.T) {
	ctx, trybots, urlMock, mockBB, _ := setup(t)
	chr := &cacher_mocks.Cacher{}
	chr.On("GetOrCacheRepoState", testutils.AnyContext, repoState2).Return(tcc_testutils.TasksCfg2, nil)
	trybots.chr = chr
	mockGetChangeInfo(t, urlMock, gerritIssue, patchProject, git.MainBranch)

	jOK := putRequestedTryJob(t, ctx, trybots, tcc_testutils.BuildTaskName, 601, "")
	jTransient := putRequestedTryJob(t, ctx, trybots, tcc_testutils.TestTaskName, 602, "")
	jAlreadyStarted := putRequestedTryJob(t, ctx, trybots, tcc_testutils.PerfTaskName, 603, "")

	mockBB.On("StartBuild", testutils.AnyContext, jOK.BuildbucketBuildId, jOK.Id, jOK.BuildbucketToken).Return(bbFakeUpdateToken, nil).Once()
	mockBB.On("StartBuild", testutils.AnyContext, jTransient.BuildbucketBuildId, jTransient.Id, jTransient.BuildbucketToken).Return("", errors.New("temporary RPC error")).Once()
	mockBB.On("StartBuild", testutils.AnyContext, jAlreadyStarted.BuildbucketBuildId, jAlreadyStarted.Id, jAlreadyStarted.BuildbucketToken).Return("", errors.New(buildAlreadyStartedErr)).Once()

	var wg sync.WaitGroup
	for _, j := range []*types.Job{jOK, jTransient, jAlreadyStarted} {
		j := j
		wg.Add(1)
		go func() {
			defer wg.Done()
			_ = trybots.startJob(ctx, j)
		}()
	}
	wg.Wait()

	gotOK, err := trybots.db.GetJobById(ctx, jOK.Id)
	require.NoError(t, err)
	require.Equal(t, types.JOB_STATUS_IN_PROGRESS, gotOK.Status)
	require.Equal(t, commit2.Hash, gotOK.Revision)

	gotTransient, err := trybots.db.GetJobById(ctx, jTransient.Id)
	require.NoError(t, err)
	require.Equal(t, types.JOB_STATUS_REQUESTED, gotTransient.Status)
	require.Empty(t, gotTransient.Revision)

	gotCanceled, err := trybots.db.GetJobById(ctx, jAlreadyStarted.Id)
	require.NoError(t, err)
	require.Equal(t, types.JOB_STATUS_CANCELED, gotCanceled.Status)

	mockBB.AssertExpectations(t)
}

func mockFinishExpectations(t *testing.T, ctx context.Context, trybots *TryJobIntegrator, mockBB *mock.Mock, topic *pubsub_mocks.Topic, j *types.Job, status buildbucketpb.Status) *mock.Call {
	update := &buildbucketpb.BuildTaskUpdate{
		BuildId: strconv.FormatInt(j.BuildbucketBuildId, 10),
		Task:    buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
	}
	b, err := proto.Marshal(update)
	require.NoError(t, err)
	result := &pubsub_mocks.PublishResult{}
	result.On("Get", testutils.AnyContext).Return("fake-server-id", nil).Once()
	topic.On("Publish", testutils.AnyContext, &pubsub.Message{Data: b}).Return(result).Once()

	return mockBB.On("UpdateBuild", testutils.AnyContext, &buildbucketpb.Build{
		Id: j.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: status,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j, trybots.buildbucketTarget, trybots.host),
			},
		},
	}, j.BuildbucketToken).Return(nil).Once()
}

func TestStartJobsLoop_ReactiveCompletionReporting(t *testing.T) {
	baseCtx, trybots, _, mockBB, topic, startReactive := setupWithModifiedJobs(t)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	startReactive(ctx)

	j1 := tryjobV2(ctx)
	j1.Status = types.JOB_STATUS_IN_PROGRESS
	require.NoError(t, trybots.db.PutJob(ctx, j1))

	j1.Status = types.JOB_STATUS_SUCCESS
	j1.Finished = ts
	mockFinishExpectations(t, ctx, trybots, &mockBB.Mock, topic, j1, buildbucketpb.Status_SUCCESS)
	require.NoError(t, trybots.db.PutJob(ctx, j1))

	require.Eventually(t, func() bool {
		got, err := trybots.db.GetJobById(ctx, j1.Id)
		return err == nil && got.BuildbucketToken == "" && got.BuildbucketLeaseKey == 0
	}, 5*time.Second, 10*time.Millisecond)

	mockBB.AssertExpectations(t)
	topic.AssertExpectations(t)
}

func TestJobsFinished_DeduplicatesConcurrentAndStaleUpdates(t *testing.T) {
	baseCtx, trybots, _, mockBB, topic, startReactive := setupWithModifiedJobs(t)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	startReactive(ctx)

	j1 := tryjobV2(ctx)
	j1.Status = types.JOB_STATUS_IN_PROGRESS
	require.NoError(t, trybots.db.PutJob(ctx, j1))

	j1.Status = types.JOB_STATUS_SUCCESS
	j1.Finished = ts
	updateEntered := make(chan struct{})
	releaseUpdate := make(chan struct{})
	mockFinishExpectations(t, ctx, trybots, &mockBB.Mock, topic, j1, buildbucketpb.Status_SUCCESS).Run(func(mock.Arguments) {
		close(updateEntered)
		<-releaseUpdate
	})
	require.NoError(t, trybots.db.PutJob(ctx, j1))
	staleCopy := j1.Copy()

	<-updateEntered
	// Concurrent periodic updateJobs must skip j1 while reactive reporting is in flight.
	require.NoError(t, trybots.updateJobs(ctx))
	close(releaseUpdate)

	require.Eventually(t, func() bool {
		got, err := trybots.db.GetJobById(ctx, j1.Id)
		return err == nil && got.BuildbucketToken == ""
	}, 5*time.Second, 10*time.Millisecond)

	// A stale snapshot arriving after completion must also be skipped.
	require.Empty(t, trybots.jobsFinished(ctx, []*types.Job{staleCopy}))
	mockBB.AssertExpectations(t)
	topic.AssertExpectations(t)
}

func TestJobsFinished_ReactiveFailureRetriedByUpdateJobs(t *testing.T) {
	baseCtx, trybots, _, mockBB, topic, startReactive := setupWithModifiedJobs(t)
	ctx, cancel := context.WithCancel(baseCtx)
	defer cancel()

	startReactive(ctx)

	j1 := tryjobV2(ctx)
	j1.Status = types.JOB_STATUS_IN_PROGRESS
	require.NoError(t, trybots.db.PutJob(ctx, j1))

	j1.Status = types.JOB_STATUS_FAILURE
	j1.Finished = ts
	failedDone := make(chan struct{})
	expectedBuild := &buildbucketpb.Build{
		Id: j1.BuildbucketBuildId,
		Output: &buildbucketpb.Build_Output{
			Status: buildbucketpb.Status_FAILURE,
		},
		Infra: &buildbucketpb.BuildInfra{
			Backend: &buildbucketpb.BuildInfra_Backend{
				Task: buildbucket_taskbackend.JobToBuildbucketTask(ctx, j1, trybots.buildbucketTarget, trybots.host),
			},
		},
	}
	mockBB.On("UpdateBuild", testutils.AnyContext, expectedBuild, j1.BuildbucketToken).Run(func(mock.Arguments) {
		close(failedDone)
	}).Return(errors.New("transient BB error")).Once()
	require.NoError(t, trybots.db.PutJob(ctx, j1))

	<-failedDone
	require.Eventually(t, func() bool {
		_, inFlight := trybots.finishing.Load(j1.Id)
		return !inFlight
	}, 5*time.Second, 10*time.Millisecond)

	// Unrelated job modifications must not immediately retry j1.
	unrelated := tryjobV2(ctx)
	unrelated.Status = types.JOB_STATUS_IN_PROGRESS
	unrelated.BuildbucketToken = ""
	require.NoError(t, trybots.db.PutJob(ctx, unrelated))
	trybots.HandleModifiedJobs(ctx, []*types.Job{unrelated.Copy()})

	got, err := trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.NotEmpty(t, got.BuildbucketToken)

	// Periodic updateJobs retries and succeeds.
	mockFinishExpectations(t, ctx, trybots, &mockBB.Mock, topic, j1, buildbucketpb.Status_FAILURE)
	require.NoError(t, trybots.updateJobs(ctx))

	got, err = trybots.db.GetJobById(ctx, j1.Id)
	require.NoError(t, err)
	require.Empty(t, got.BuildbucketToken)
	mockBB.AssertExpectations(t)
	topic.AssertExpectations(t)
}
