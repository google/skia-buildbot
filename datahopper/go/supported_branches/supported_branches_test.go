// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package supported_branches

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"testing"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/stretchr/testify/require"
	apipb "go.chromium.org/luci/swarming/proto/api_v2"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/gitiles"
	gitiles_mocks "go.skia.org/infra/go/gitiles/mocks"
	"go.skia.org/infra/go/metrics2"
	metrics_util "go.skia.org/infra/go/metrics2/testutils"
	"go.skia.org/infra/go/supported_branches"
	"go.skia.org/infra/go/swarming"
	swarming_mocks "go.skia.org/infra/go/swarming/v2/mocks"
	"go.skia.org/infra/go/testutils"
	"go.skia.org/infra/task_scheduler/go/specs"
)

const (
	testSwarmingServer = "chromium-swarm.appspot.com"
	testPoolSkia       = "Skia"
	testPoolSkiaIOS    = "SkiaIOS"
	testRepoSkia       = "https://skia.googlesource.com/skia.git"
	testRepoEskia      = "https://skia.googlesource.com/eskia.git"
	testRepoEmpty      = "https://skia.googlesource.com/skia_internal.git"
)

func getPromClient() metrics2.Client {
	prometheus.DefaultRegisterer = prometheus.NewRegistry()
	return metrics2.NewPromClient()
}

func makeTasksCfgJSON(t *testing.T, cfg *specs.TasksCfg) []byte {
	t.Helper()
	if cfg.CasSpecs == nil {
		cfg.CasSpecs = map[string]*specs.CasSpec{
			"empty": {Digest: "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855/0"},
		}
	}
	for _, ts := range cfg.Tasks {
		if ts.CasSpec == "" {
			ts.CasSpec = "empty"
		}
	}
	b, err := specs.EncodeTasksCfg(cfg)
	require.NoError(t, err)
	return b
}

func makeSupportedBranchesJSON(t *testing.T, refs ...string) []byte {
	t.Helper()
	branches := make([]*supported_branches.SupportedBranch, 0, len(refs))
	for _, ref := range refs {
		branches = append(branches, &supported_branches.SupportedBranch{Ref: ref})
	}
	b, err := json.Marshal(&supported_branches.SupportedBranchesConfig{Branches: branches})
	require.NoError(t, err)
	return b
}

func makeBot(id string, dims map[string][]string) *apipb.BotInfo {
	pairs := make([]*apipb.StringListPair, 0, len(dims))
	for k, v := range dims {
		pairs = append(pairs, &apipb.StringListPair{Key: k, Value: v})
	}
	return &apipb.BotInfo{
		BotId:      id,
		Dimensions: pairs,
	}
}

func listPoolReq(pool string) *apipb.BotsRequest {
	return &apipb.BotsRequest{
		Dimensions: []*apipb.StringPair{
			{Key: swarming.DIMENSION_POOL_KEY, Value: pool},
		},
		Limit: 1000,
	}
}

func assertMetricAbsent(t *testing.T, name string, tags map[string]string) {
	t.Helper()
	require.Contains(t, metrics_util.GetRecordedMetric(t, name, tags), "Could not find anything for")
}

func TestBotCanRunTask(t *testing.T) {
	bot := map[string][]string{
		"pool": {"Skia"},
		"os":   {"Linux", "Ubuntu", "Ubuntu-24.04", "Ubuntu-24.04.4"},
		"gpu":  {"10de", "10de:1cb3"},
	}
	p1, pool1, err := parseTaskDims([]string{"gpu:10de:1cb3", "os:Ubuntu-24.04", "pool:Skia"})
	require.NoError(t, err)
	require.Equal(t, "Skia", pool1)
	require.True(t, botCanRunTask(bot, p1))

	p2, _, err := parseTaskDims([]string{"os:Windows-11", "pool:Skia"})
	require.NoError(t, err)
	require.False(t, botCanRunTask(bot, p2))

	// Swarming "|" OR-dimensions.
	p3, _, err := parseTaskDims([]string{"os:Debian-12|Ubuntu-24.04", "pool:Skia"})
	require.NoError(t, err)
	require.True(t, botCanRunTask(bot, p3))

	p4, _, err := parseTaskDims([]string{"os:Debian-12|Windows-11", "pool:Skia"})
	require.NoError(t, err)
	require.False(t, botCanRunTask(bot, p4))
}

func TestCycle_MainBotMatchingAndSupportedBranchTasks(t *testing.T) {
	ctx := context.Background()
	pc := getPromClient()
	ms := &swarming_mocks.SwarmingV2Client{}
	defer ms.AssertExpectations(t)

	botQuarantined := makeBot("bot-win-quarantined", map[string][]string{
		"pool": {testPoolSkia},
		"os":   {"Windows-11-26100"},
	})
	botQuarantined.Quarantined = true

	botDead := makeBot("bot-dead", map[string][]string{
		"pool": {testPoolSkia},
		"os":   {"Android"},
	})
	botDead.IsDead = true

	botMaint := makeBot("bot-maint", map[string][]string{
		"pool": {testPoolSkia},
		"os":   {"ChromeOS"},
	})
	botMaint.MaintenanceMsg = "rebooting"

	botDeleted := makeBot("bot-deleted", map[string][]string{
		"pool": {testPoolSkia},
		"os":   {"Mac-12.7"},
	})
	botDeleted.Deleted = true

	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
		Items: []*apipb.BotInfo{
			makeBot("bot-ubuntu", map[string][]string{
				"pool": {testPoolSkia},
				"os":   {"Linux", "Ubuntu-24.04"},
			}),
			makeBot("bot-mac145", map[string][]string{
				"pool": {testPoolSkia},
				"os":   {"Mac", "Mac-14.5"},
			}),
			makeBot("bot-evk", map[string][]string{
				"pool":        {testPoolSkia},
				"device_type": {"MIMXRT595-EVK"},
			}),
			makeBot("bot-drift", map[string][]string{
				"pool": {testPoolSkia},
				"os":   {"Windows-11-26300"},
			}),
			botQuarantined,
			botDead,
			botMaint,
			botDeleted,
		},
	}, nil).Once()

	// Repo 1: skia.git with supported-branches.json (main + chrome/m150).
	skiaRepo := &gitiles_mocks.GitilesRepo{}
	defer skiaRepo.AssertExpectations(t)
	skiaRepo.On("URL").Return(testRepoSkia)
	skiaRepo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		makeSupportedBranchesJSON(t, git.DefaultRef, "refs/heads/chrome/m150"), nil,
	)

	skiaMainCfg := makeTasksCfgJSON(t, &specs.TasksCfg{
		Jobs: map[string]*specs.JobSpec{
			"Test-Ubuntu": {TaskSpecs: []string{"Test-Ubuntu"}},
			"Test-Win":    {TaskSpecs: []string{"Test-Win"}},
			"Test-IOS":    {TaskSpecs: []string{"Test-IOS"}},
		},
		Tasks: map[string]*specs.TaskSpec{
			"Build-Ubuntu": {
				Dimensions: []string{"pool:Skia", "os:Ubuntu-24.04"},
			},
			"Test-Ubuntu": {
				Dependencies: []string{"Build-Ubuntu"},
				Dimensions:   []string{"os:Ubuntu-24.04", "pool:Skia"},
			},
			"Test-Win": {
				// Only matches quarantined bot-win-quarantined; still counted since it is not deleted.
				Dimensions: []string{"pool:Skia", "os:Windows-11-26100"},
			},
			"Test-IOS": {
				// Pool SkiaIOS is not in monitoredPools, so skipped in task metric.
				Dimensions: []string{"pool:SkiaIOS", "os:iOS-18.4"},
			},
		},
		CommitQueue: map[string]*specs.CommitQueueJobConfig{
			"Test-Ubuntu": {},
			"Test-Win":    {},
		},
	})
	skiaRepo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(skiaMainCfg, nil).Once()

	skiaM150Cfg := makeTasksCfgJSON(t, &specs.TasksCfg{
		Jobs: map[string]*specs.JobSpec{
			"Build-Mac145": {TaskSpecs: []string{"Build-Mac145"}},
			"Test-OldMac":  {TaskSpecs: []string{"Test-OldMac"}},
		},
		Tasks: map[string]*specs.TaskSpec{
			"Build-Mac145": {
				Dimensions: []string{"pool:Skia", "os:Mac-14.5"},
			},
			"Test-OldMac": {
				// Only deleted bot matches Mac-12.7 -> 0 non-deleted bots.
				Dimensions: []string{"pool:Skia", "os:Mac-12.7"},
			},
		},
		CommitQueue: map[string]*specs.CommitQueueJobConfig{
			"Build-Mac145": {},
			"Test-OldMac":  {},
		},
	})
	skiaRepo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, "refs/heads/chrome/m150").Return(skiaM150Cfg, nil).Once()

	// Repo 2: eskia.git without supported-branches.json, with tasks.json on main.
	eskiaRepo := &gitiles_mocks.GitilesRepo{}
	defer eskiaRepo.AssertExpectations(t)
	eskiaRepo.On("URL").Return(testRepoEskia)
	eskiaRepo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	)
	eskiaMainCfg := makeTasksCfgJSON(t, &specs.TasksCfg{
		Jobs: map[string]*specs.JobSpec{
			"Test-EVK": {TaskSpecs: []string{"Test-EVK"}},
		},
		Tasks: map[string]*specs.TaskSpec{
			"Test-EVK": {
				Dimensions: []string{"pool:Skia", "device_type:MIMXRT595-EVK"},
			},
		},
	})
	eskiaRepo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(eskiaMainCfg, nil).Once()

	// Repo 3: skia_internal.git without supported-branches.json or tasks.json.
	emptyRepo := &gitiles_mocks.GitilesRepo{}
	defer emptyRepo.AssertExpectations(t)
	emptyRepo.On("URL").Return(testRepoEmpty)
	emptyRepo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	)
	emptyRepo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	)

	// Pass duplicate pool entry to verify monitoredPools deduplication issues only one ListBots call.
	newMetrics, err := cycle(
		ctx,
		[]gitiles.GitilesRepo{skiaRepo, eskiaRepo, emptyRepo},
		map[metrics2.Int64Metric]struct{}{},
		ms,
		testSwarmingServer,
		[]string{testPoolSkia, testPoolSkia},
		pc,
	)
	require.NoError(t, err)
	require.NotEmpty(t, newMetrics)

	// 1. Verify num_matching_main_branch_tasks_for_bot (only main branch counts; all non-deleted bots emitted).
	require.Equal(t, "2", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-ubuntu", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-mac145", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-evk", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-drift", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-win-quarantined", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-dead", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-maint", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	assertMetricAbsent(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-deleted", "pool": testPoolSkia, "swarming": testSwarmingServer,
	})

	// 2. Verify num_matching_bots_for_task counts all non-deleted bots (including quarantined).
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoSkia, "branch": git.DefaultRef, "pool": testPoolSkia, "dimensions": "os:Ubuntu-24.04, pool:Skia",
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoSkia, "branch": git.DefaultRef, "pool": testPoolSkia, "dimensions": "os:Windows-11-26100, pool:Skia",
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoSkia, "branch": "refs/heads/chrome/m150", "pool": testPoolSkia, "dimensions": "os:Mac-14.5, pool:Skia",
	}))
	require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoSkia, "branch": "refs/heads/chrome/m150", "pool": testPoolSkia, "dimensions": "os:Mac-12.7, pool:Skia",
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoEskia, "branch": git.DefaultRef, "pool": testPoolSkia, "dimensions": "device_type:MIMXRT595-EVK, pool:Skia",
	}))

	// Unmonitored pool (SkiaIOS) must NOT have metrics emitted.
	assertMetricAbsent(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoSkia, "branch": git.DefaultRef, "pool": testPoolSkiaIOS, "dimensions": "os:iOS-18.4, pool:SkiaIOS",
	})

	// 3. Verify CQ metrics count all non-deleted bots (quarantined -> 1, deleted -> 0).
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricBranchExists, map[string]string{
		"repo": testRepoSkia, "branch": git.DefaultRef,
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricBotExists, map[string]string{
		"repo": testRepoSkia, "branch": git.DefaultRef, "tryjob": "Test-Ubuntu",
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricBotExists, map[string]string{
		"repo": testRepoSkia, "branch": git.DefaultRef, "tryjob": "Test-Win",
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricBotExists, map[string]string{
		"repo": testRepoSkia, "branch": "refs/heads/chrome/m150", "tryjob": "Build-Mac145",
	}))
	require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricBotExists, map[string]string{
		"repo": testRepoSkia, "branch": "refs/heads/chrome/m150", "tryjob": "Test-OldMac",
	}))
}

func TestCycle_SupportedBranchesWithoutMain(t *testing.T) {
	t.Run("main tasks.json present counts for bots without emitting branch metrics for main", func(t *testing.T) {
		ctx := context.Background()
		pc := getPromClient()
		ms := &swarming_mocks.SwarmingV2Client{}
		defer ms.AssertExpectations(t)

		ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
			Items: []*apipb.BotInfo{
				makeBot("bot-main", map[string][]string{"pool": {testPoolSkia}, "os": {"Ubuntu-24.04"}}),
			},
		}, nil).Once()

		repo := &gitiles_mocks.GitilesRepo{}
		defer repo.AssertExpectations(t)
		repo.On("URL").Return(testRepoSkia)
		repo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
			makeSupportedBranchesJSON(t, "refs/heads/chrome/m150"), nil,
		)
		repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
			makeTasksCfgJSON(t, &specs.TasksCfg{
				Jobs:  map[string]*specs.JobSpec{"Main-Job": {TaskSpecs: []string{"Main-Job"}}},
				Tasks: map[string]*specs.TaskSpec{"Main-Job": {Dimensions: []string{"pool:Skia", "os:Ubuntu-24.04"}}},
			}), nil,
		).Once()
		repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, "refs/heads/chrome/m150").Return(
			makeTasksCfgJSON(t, &specs.TasksCfg{
				Jobs:  map[string]*specs.JobSpec{"M150-Job": {TaskSpecs: []string{"M150-Job"}}},
				Tasks: map[string]*specs.TaskSpec{"M150-Job": {Dimensions: []string{"pool:Skia", "os:Ubuntu-22.04"}}},
			}), nil,
		).Once()

		_, err := cycle(ctx, []gitiles.GitilesRepo{repo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
		require.NoError(t, err)

		require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
			"bot": "bot-main", "pool": testPoolSkia, "swarming": testSwarmingServer,
		}))
		assertMetricAbsent(t, metricBranchExists, map[string]string{
			"repo": testRepoSkia, "branch": git.DefaultRef,
		})
		assertMetricAbsent(t, metricMatchingBotsForTask, map[string]string{
			"repo": testRepoSkia, "branch": git.DefaultRef, "pool": testPoolSkia, "dimensions": "os:Ubuntu-24.04, pool:Skia",
		})
		require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
			"repo": testRepoSkia, "branch": "refs/heads/chrome/m150", "pool": testPoolSkia, "dimensions": "os:Ubuntu-22.04, pool:Skia",
		}))
	})

	t.Run("main tasks.json missing is skipped without error", func(t *testing.T) {
		ctx := context.Background()
		pc := getPromClient()
		ms := &swarming_mocks.SwarmingV2Client{}
		defer ms.AssertExpectations(t)

		ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
			Items: []*apipb.BotInfo{
				makeBot("bot-1", map[string][]string{"pool": {testPoolSkia}, "os": {"Ubuntu-22.04"}}),
			},
		}, nil).Once()

		repo := &gitiles_mocks.GitilesRepo{}
		defer repo.AssertExpectations(t)
		repo.On("URL").Return(testRepoSkia)
		repo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
			makeSupportedBranchesJSON(t, "refs/heads/chrome/m150"), nil,
		)
		repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
			nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
		).Once()
		repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, "refs/heads/chrome/m150").Return(
			makeTasksCfgJSON(t, &specs.TasksCfg{
				Jobs:  map[string]*specs.JobSpec{"M150-Job": {TaskSpecs: []string{"M150-Job"}}},
				Tasks: map[string]*specs.TaskSpec{"M150-Job": {Dimensions: []string{"pool:Skia", "os:Ubuntu-22.04"}}},
			}), nil,
		).Once()

		_, err := cycle(ctx, []gitiles.GitilesRepo{repo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
		require.NoError(t, err)

		require.Equal(t, "0", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
			"bot": "bot-1", "pool": testPoolSkia, "swarming": testSwarmingServer,
		}))
		require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
			"repo": testRepoSkia, "branch": "refs/heads/chrome/m150", "pool": testPoolSkia, "dimensions": "os:Ubuntu-22.04, pool:Skia",
		}))
	})

	t.Run("main listed in supported-branches.json and tasks.json 404 returns error", func(t *testing.T) {
		ctx := context.Background()
		pc := getPromClient()
		ms := &swarming_mocks.SwarmingV2Client{}
		defer ms.AssertExpectations(t)

		ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{}, nil).Once()

		repo := &gitiles_mocks.GitilesRepo{}
		defer repo.AssertExpectations(t)
		repo.On("URL").Return(testRepoSkia)
		repo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
			makeSupportedBranchesJSON(t, git.DefaultRef), nil,
		)
		repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
			nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
		).Once()

		newMetrics, err := cycle(ctx, []gitiles.GitilesRepo{repo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
		require.Error(t, err)
		require.Nil(t, newMetrics)
	})
}

func TestCycle_MalformedTasksJSONContaining404ReturnsError(t *testing.T) {
	ctx := context.Background()
	pc := getPromClient()
	ms := &swarming_mocks.SwarmingV2Client{}
	defer ms.AssertExpectations(t)

	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
		Items: []*apipb.BotInfo{
			makeBot("bot-evk", map[string][]string{"pool": {testPoolSkia}, "device_type": {"MIMXRT595-EVK"}}),
		},
	}, nil).Once()

	repo := &gitiles_mocks.GitilesRepo{}
	defer repo.AssertExpectations(t)
	repo.On("URL").Return(testRepoEskia)
	repo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	)
	// Invalid JSON whose body includes "404" (e.g. inside a CAS digest); must not be misclassified as missing.
	repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
		[]byte(`{"casSpecs": {"x": {"digest": "deadbeef404cafebabe/0"}}, broken`), nil,
	).Once()

	newMetrics, err := cycle(ctx, []gitiles.GitilesRepo{repo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
	require.Error(t, err)
	require.Nil(t, newMetrics)
}

func TestCycle_NonSentinel404StringReturnsError(t *testing.T) {
	ctx := context.Background()
	pc := getPromClient()
	ms := &swarming_mocks.SwarmingV2Client{}
	defer ms.AssertExpectations(t)

	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{}, nil).Once()

	repo := &gitiles_mocks.GitilesRepo{}
	defer repo.AssertExpectations(t)
	repo.On("URL").Return(testRepoEskia)
	repo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, errors.New("404 Not Found"),
	).Once()

	newMetrics, err := cycle(ctx, []gitiles.GitilesRepo{repo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
	require.Error(t, err)
	require.Nil(t, newMetrics)
}

func TestCycle_DeduplicatesMultiPoolBotWhenCounting(t *testing.T) {
	ctx := context.Background()
	pc := getPromClient()
	ms := &swarming_mocks.SwarmingV2Client{}
	defer ms.AssertExpectations(t)

	sharedBot := makeBot("bot-shared", map[string][]string{
		"pool": {testPoolSkia, testPoolSkiaIOS},
		"os":   {"Mac-15"},
	})
	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
		Items: []*apipb.BotInfo{sharedBot},
	}, nil).Once()
	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkiaIOS)).Return(&apipb.BotInfoListResponse{
		Items: []*apipb.BotInfo{sharedBot},
	}, nil).Once()

	repo := &gitiles_mocks.GitilesRepo{}
	defer repo.AssertExpectations(t)
	repo.On("URL").Return(testRepoSkia)
	repo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	)
	repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
		makeTasksCfgJSON(t, &specs.TasksCfg{
			Jobs:  map[string]*specs.JobSpec{"Mac-Job": {TaskSpecs: []string{"Mac-Job"}}},
			Tasks: map[string]*specs.TaskSpec{"Mac-Job": {Dimensions: []string{"pool:Skia", "os:Mac-15"}}},
		}), nil,
	).Once()

	_, err := cycle(ctx, []gitiles.GitilesRepo{repo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia, testPoolSkiaIOS}, pc)
	require.NoError(t, err)

	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoSkia, "branch": git.DefaultRef, "pool": testPoolSkia, "dimensions": "os:Mac-15, pool:Skia",
	}))
}

func TestCycle_ListBotsError(t *testing.T) {
	ctx := context.Background()
	pc := getPromClient()
	ms := &swarming_mocks.SwarmingV2Client{}
	defer ms.AssertExpectations(t)

	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(nil, errors.New("swarming unavailable")).Once()

	newMetrics, err := cycle(ctx, nil, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
	require.Error(t, err)
	require.Nil(t, newMetrics)
}

func TestCycle_TransientErrorPreservesMetrics(t *testing.T) {
	ctx := context.Background()
	pc := getPromClient()
	ms := &swarming_mocks.SwarmingV2Client{}
	defer ms.AssertExpectations(t)

	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
		Items: []*apipb.BotInfo{
			makeBot("bot-ubuntu", map[string][]string{
				"pool": {testPoolSkia},
				"os":   {"Ubuntu-24.04"},
			}),
		},
	}, nil).Twice()

	goodRepo := &gitiles_mocks.GitilesRepo{}
	defer goodRepo.AssertExpectations(t)
	goodRepo.On("URL").Return(testRepoSkia)
	goodRepo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	)
	goodRepo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
		makeTasksCfgJSON(t, &specs.TasksCfg{
			Jobs:  map[string]*specs.JobSpec{"Test-Ubuntu": {TaskSpecs: []string{"Test-Ubuntu"}}},
			Tasks: map[string]*specs.TaskSpec{"Test-Ubuntu": {Dimensions: []string{"pool:Skia", "os:Ubuntu-24.04"}}},
		}), nil,
	)

	flakyRepo := &gitiles_mocks.GitilesRepo{}
	defer flakyRepo.AssertExpectations(t)
	flakyRepo.On("URL").Return(testRepoEskia)
	// First cycle succeeds.
	flakyRepo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	).Once()
	flakyRepo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
		makeTasksCfgJSON(t, &specs.TasksCfg{
			Jobs:  map[string]*specs.JobSpec{"Test-Ubuntu-2": {TaskSpecs: []string{"Test-Ubuntu-2"}}},
			Tasks: map[string]*specs.TaskSpec{"Test-Ubuntu-2": {Dimensions: []string{"pool:Skia", "os:Ubuntu-24.04"}}},
		}), nil,
	).Once()
	// Second cycle fails transiently on flakyRepo.
	flakyRepo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, errors.New("503 Service Unavailable"),
	).Once()

	m1, err := cycle(ctx, []gitiles.GitilesRepo{goodRepo, flakyRepo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
	require.NoError(t, err)
	require.Equal(t, "2", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-ubuntu", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))

	m2, err := cycle(ctx, []gitiles.GitilesRepo{goodRepo, flakyRepo}, m1, ms, testSwarmingServer, []string{testPoolSkia}, pc)
	require.Error(t, err)
	require.Nil(t, m2)

	// Previous metric values must remain intact (not overwritten or deleted).
	require.Equal(t, "2", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-ubuntu", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingBotsForTask, map[string]string{
		"repo": testRepoEskia, "branch": git.DefaultRef, "pool": testPoolSkia, "dimensions": "os:Ubuntu-24.04, pool:Skia",
	}))
}

func TestCycle_DeletesStaleMetrics(t *testing.T) {
	ctx := context.Background()
	pc := getPromClient()
	ms := &swarming_mocks.SwarmingV2Client{}
	defer ms.AssertExpectations(t)

	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
		Items: []*apipb.BotInfo{
			makeBot("bot-1", map[string][]string{"pool": {testPoolSkia}, "os": {"Ubuntu-24.04"}}),
			makeBot("bot-2", map[string][]string{"pool": {testPoolSkia}, "os": {"Ubuntu-24.04"}}),
		},
	}, nil).Once()
	ms.On("ListBots", testutils.AnyContext, listPoolReq(testPoolSkia)).Return(&apipb.BotInfoListResponse{
		Items: []*apipb.BotInfo{
			makeBot("bot-1", map[string][]string{"pool": {testPoolSkia}, "os": {"Ubuntu-24.04"}}),
		},
	}, nil).Once()

	repo := &gitiles_mocks.GitilesRepo{}
	defer repo.AssertExpectations(t)
	repo.On("URL").Return(testRepoSkia)
	repo.On("ReadFileAtRef", testutils.AnyContext, supported_branches.SUPPORTED_BRANCHES_FILE, supported_branches.SUPPORTED_BRANCHES_REF).Return(
		nil, fmt.Errorf("fetching file: %w", gitiles.ErrNotFound),
	)
	repo.On("ReadFileAtRef", testutils.AnyContext, specs.TASKS_CFG_FILE, git.DefaultRef).Return(
		makeTasksCfgJSON(t, &specs.TasksCfg{
			Jobs:  map[string]*specs.JobSpec{"Test-Ubuntu": {TaskSpecs: []string{"Test-Ubuntu"}}},
			Tasks: map[string]*specs.TaskSpec{"Test-Ubuntu": {Dimensions: []string{"pool:Skia", "os:Ubuntu-24.04"}}},
		}), nil,
	)

	m1, err := cycle(ctx, []gitiles.GitilesRepo{repo}, map[metrics2.Int64Metric]struct{}{}, ms, testSwarmingServer, []string{testPoolSkia}, pc)
	require.NoError(t, err)
	require.Equal(t, "1", metrics_util.GetRecordedMetric(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-2", "pool": testPoolSkia, "swarming": testSwarmingServer,
	}))

	// On cycle 2, bot-2 is gone and its metric should be deleted.
	m2, err := cycle(ctx, []gitiles.GitilesRepo{repo}, m1, ms, testSwarmingServer, []string{testPoolSkia}, pc)
	require.NoError(t, err)
	require.NotEmpty(t, m2)
	assertMetricAbsent(t, metricMatchingMainBranchTasksForBot, map[string]string{
		"bot": "bot-2", "pool": testPoolSkia, "swarming": testSwarmingServer,
	})
}
