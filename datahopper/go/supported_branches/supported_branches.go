// Copyright 2019 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package supported_branches

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/gitiles"
	"go.skia.org/infra/go/metrics2"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/supported_branches"
	"go.skia.org/infra/go/swarming"
	swarmingv2 "go.skia.org/infra/go/swarming/v2"
	"go.skia.org/infra/go/util"
	"go.skia.org/infra/task_scheduler/go/specs"
)

const (
	// This metric indicates whether or not a given branch has a valid
	// commit queue config; its value is 0 (false) or 1 (true).
	metricBranchExists = "cq_cfg_branch_exists"

	// This metric indicates whether or not a given CQ tryjob for a
	// particular branch exists in tasks.json for that branch; its value
	// is 0 (false) or 1 (true).
	metricTryJobExists = "cq_cfg_tryjob_exists"

	// This metric indicates whether or not non-deleted bots exist which are
	// able to run a given CQ tryjob for a given branch. Its value is 0 (false)
	// or 1 (true).
	metricBotExists = "cq_cfg_bot_exists_for_tryjob"

	// This metric records how many tasks on the main branch of any configured
	// repo a given non-deleted Swarming bot can run.
	metricMatchingMainBranchTasksForBot = "num_matching_main_branch_tasks_for_bot"

	// This metric records how many non-deleted Swarming bots match a given task
	// dimension set on a supported branch.
	metricMatchingBotsForTask = "num_matching_bots_for_task"
)

// parsedTaskDims maps each Swarming dimension key to a slice of required
// clauses (ANDed together); each clause is a slice of "|" OR-alternatives.
type parsedTaskDims map[string][][]string

type botDimensions struct {
	id   string
	pool string
	dims map[string][]string
}

type taskDimGroup struct {
	pool       string
	dimsKey    string
	parsedDims parsedTaskDims
	taskNames  []string
}

type mainTaskDimGroup struct {
	parsedDims parsedTaskDims
	taskCount  int
}

type cqJobDimRef struct {
	dimsKey        string
	sampleTaskName string
}

type loadedCQJob struct {
	name    string
	exists  bool
	dimRefs []cqJobDimRef
}

type loadedBranch struct {
	ref    string
	groups map[string]*taskDimGroup
	cqJobs []loadedCQJob
}

type loadedRepo struct {
	url                string
	hasSupportedConfig bool
	mainGroups         map[string]*taskDimGroup
	branches           []*loadedBranch
}

func parseTaskDims(sortedDims []string) (parsedTaskDims, string, error) {
	rawDims, err := swarming.ParseDimensions(sortedDims)
	if err != nil {
		return nil, "", err
	}
	parsed := make(parsedTaskDims, len(rawDims))
	for k, vals := range rawDims {
		clauses := make([][]string, 0, len(vals))
		for _, v := range vals {
			clauses = append(clauses, strings.Split(v, "|"))
		}
		parsed[k] = clauses
	}
	pool := ""
	if poolVals := rawDims[swarming.DIMENSION_POOL_KEY]; len(poolVals) > 0 {
		pool = poolVals[0]
	}
	return parsed, pool, nil
}

// botCanRunTask returns true iff a bot with the given dimensions is able to
// run a task with the given pre-parsed dimensions.
func botCanRunTask(botDims map[string][]string, taskDims parsedTaskDims) bool {
	for k, clauses := range taskDims {
		botVals := botDims[k]
		for _, alts := range clauses {
			matched := false
			for _, alt := range alts {
				if util.In(alt, botVals) {
					matched = true
					break
				}
			}
			if !matched {
				return false
			}
		}
	}
	return true
}

func countMatchingBots(bots []botDimensions, taskDims parsedTaskDims) int64 {
	var count int64
	for _, bot := range bots {
		if botCanRunTask(bot.dims, taskDims) {
			count++
		}
	}
	return count
}

func hasMatchingBot(bots []botDimensions, taskDims parsedTaskDims) bool {
	for _, bot := range bots {
		if botCanRunTask(bot.dims, taskDims) {
			return true
		}
	}
	return false
}

// collectJobTasks populates dst with all task names referenced by jobSpec
// (directly or via transitive task dependencies).
func collectJobTasks(tasksCfg *specs.TasksCfg, jobSpec *specs.JobSpec, dst map[string]struct{}) {
	var add func(string)
	add = func(name string) {
		if _, exists := dst[name]; exists {
			return
		}
		taskSpec := tasksCfg.Tasks[name]
		if taskSpec == nil {
			return
		}
		dst[name] = struct{}{}
		for _, dep := range taskSpec.Dependencies {
			add(dep)
		}
	}
	for _, task := range jobSpec.TaskSpecs {
		add(task)
	}
}

// groupTasksByDimensions groups tasks by their canonical sorted dimension set
// and returns a map of each task name to its canonical dimension group key.
func groupTasksByDimensions(tasks map[string]*specs.TaskSpec) (map[string]*taskDimGroup, map[string]string, error) {
	groups := map[string]*taskDimGroup{}
	taskDimKey := make(map[string]string, len(tasks))
	for taskName, taskSpec := range tasks {
		sortedDims := slices.Clone(taskSpec.Dimensions)
		sort.Strings(sortedDims)
		sortedDims = slices.Compact(sortedDims)
		dimsKey := strings.Join(sortedDims, ", ")
		g, ok := groups[dimsKey]
		if !ok {
			parsedDims, pool, err := parseTaskDims(sortedDims)
			if err != nil {
				return nil, nil, skerr.Wrapf(err, "failed to parse dimensions for %s; dims: %+v", taskName, taskSpec.Dimensions)
			}
			g = &taskDimGroup{
				pool:       pool,
				dimsKey:    dimsKey,
				parsedDims: parsedDims,
			}
			groups[dimsKey] = g
		}
		g.taskNames = append(g.taskNames, taskName)
		taskDimKey[taskName] = dimsKey
	}
	for _, g := range groups {
		sort.Strings(g.taskNames)
	}
	return groups, taskDimKey, nil
}

// loadBranch fetches and summarizes tasks.json for a single repo ref, dropping
// the full parsed TasksCfg before returning. When allowNotFound is true,
// gitiles.ErrNotFound returns (nil, nil); other errors are fatal.
func loadBranch(ctx context.Context, repo gitiles.GitilesRepo, ref string, includeCQ, allowNotFound bool) (*loadedBranch, error) {
	tasksContents, err := repo.ReadFileAtRef(ctx, specs.TASKS_CFG_FILE, ref)
	if err != nil {
		if allowNotFound && errors.Is(err, gitiles.ErrNotFound) {
			return nil, nil
		}
		return nil, skerr.Wrapf(err, "failed to read %s on %s of %s", specs.TASKS_CFG_FILE, ref, repo.URL())
	}
	tasksCfg, err := specs.ParseTasksCfg(string(tasksContents))
	if err != nil {
		return nil, skerr.Wrapf(err, "failed to parse %s on %s of %s", specs.TASKS_CFG_FILE, ref, repo.URL())
	}
	groups, taskDimKey, err := groupTasksByDimensions(tasksCfg.Tasks)
	if err != nil {
		return nil, skerr.Wrapf(err, "failed to group tasks on %s of %s", ref, repo.URL())
	}

	var cqJobs []loadedCQJob
	if includeCQ {
		cqJobs = make([]loadedCQJob, 0, len(tasksCfg.CommitQueue))
		for job := range tasksCfg.CommitQueue {
			jobSpec, ok := tasksCfg.Jobs[job]
			entry := loadedCQJob{
				name:   job,
				exists: ok,
			}
			if ok {
				taskSet := map[string]struct{}{}
				collectJobTasks(tasksCfg, jobSpec, taskSet)
				taskNames := make([]string, 0, len(taskSet))
				for name := range taskSet {
					taskNames = append(taskNames, name)
				}
				sort.Strings(taskNames)
				seenDimKeys := make(map[string]bool, len(taskNames))
				for _, taskName := range taskNames {
					dk := taskDimKey[taskName]
					if seenDimKeys[dk] {
						continue
					}
					seenDimKeys[dk] = true
					entry.dimRefs = append(entry.dimRefs, cqJobDimRef{
						dimsKey:        dk,
						sampleTaskName: taskName,
					})
				}
			}
			cqJobs = append(cqJobs, entry)
		}
	}

	return &loadedBranch{
		ref:    ref,
		groups: groups,
		cqJobs: cqJobs,
	}, nil
}

// loadRepo fetches supported-branches.json and all needed tasks.json files for
// a single repo before any metrics are mutated.
func loadRepo(ctx context.Context, repo gitiles.GitilesRepo) (*loadedRepo, error) {
	sbc, err := supported_branches.ReadConfigFromRepo(ctx, repo)
	if err != nil {
		if errors.Is(err, gitiles.ErrNotFound) {
			sklog.Infof("No supported branches file found for %s; checking %s only.", repo.URL(), git.DefaultRef)
			sbc = nil
		} else {
			return nil, skerr.Wrapf(err, "failed to get supported branches for %s", repo.URL())
		}
	}

	mainInSupportedBranches := false
	if sbc != nil {
		for _, branch := range sbc.Branches {
			if branch.Ref == git.DefaultRef {
				mainInSupportedBranches = true
				break
			}
		}
	}

	mainBranch, err := loadBranch(ctx, repo, git.DefaultRef, mainInSupportedBranches, !mainInSupportedBranches)
	if err != nil {
		return nil, err
	}
	if mainBranch == nil {
		sklog.Infof("Skipping %s for %s; no %s found.", repo.URL(), git.DefaultRef, specs.TASKS_CFG_FILE)
	}

	lr := &loadedRepo{
		url:                repo.URL(),
		hasSupportedConfig: sbc != nil,
	}
	if mainBranch != nil {
		lr.mainGroups = mainBranch.groups
	}

	if sbc == nil {
		if mainBranch != nil {
			lr.branches = append(lr.branches, mainBranch)
		}
		return lr, nil
	}

	for _, branch := range sbc.Branches {
		if branch.Ref == git.DefaultRef && mainBranch != nil {
			lr.branches = append(lr.branches, mainBranch)
			continue
		}
		br, err := loadBranch(ctx, repo, branch.Ref, true, false)
		if err != nil {
			return nil, err
		}
		lr.branches = append(lr.branches, br)
	}
	return lr, nil
}

func emitRepoMetrics(lr *loadedRepo, metricsClient metrics2.Client, newMetrics map[metrics2.Int64Metric]struct{}, uniqueBots []botDimensions, monitoredPools map[string]bool) {
	for _, br := range lr.branches {
		botExistsCache := make(map[string]bool, len(br.groups))
		for dimsKey, g := range br.groups {
			// Skip tasks targeting pools this datahopper instance does not
			// monitor (e.g. pools on a separate Swarming server).
			if !monitoredPools[g.pool] {
				continue
			}
			matchingBots := countMatchingBots(uniqueBots, g.parsedDims)
			botExistsCache[dimsKey] = matchingBots > 0
			if matchingBots == 0 {
				sklog.Infof("No bot exists for %d task(s) on %s in %s with dimensions [%s] (e.g. %s)", len(g.taskNames), br.ref, lr.url, g.dimsKey, g.taskNames[0])
			}
			m := metricsClient.GetInt64Metric(metricMatchingBotsForTask, map[string]string{
				"repo":       lr.url,
				"branch":     br.ref,
				"pool":       g.pool,
				"dimensions": g.dimsKey,
			})
			m.Update(matchingBots)
			newMetrics[m] = struct{}{}
		}

		if !lr.hasSupportedConfig {
			continue
		}

		branchExistsMetric := metricsClient.GetInt64Metric(metricBranchExists, map[string]string{
			"repo":   lr.url,
			"branch": br.ref,
		})
		branchExistsMetric.Update(1)
		newMetrics[branchExistsMetric] = struct{}{}

		for _, job := range br.cqJobs {
			jobExists := int64(0)
			if job.exists {
				jobExists = 1
			}
			jobExistsMetric := metricsClient.GetInt64Metric(metricTryJobExists, map[string]string{
				"repo":   lr.url,
				"branch": br.ref,
				"tryjob": job.name,
			})
			jobExistsMetric.Update(jobExists)
			newMetrics[jobExistsMetric] = struct{}{}

			if job.exists {
				botExists := int64(1)
				for _, ref := range job.dimRefs {
					ok, cached := botExistsCache[ref.dimsKey]
					if !cached {
						ok = hasMatchingBot(uniqueBots, br.groups[ref.dimsKey].parsedDims)
						botExistsCache[ref.dimsKey] = ok
					}
					if !ok {
						botExists = 0
						sklog.Warningf("No bot can run %s on %s in %s", ref.sampleTaskName, br.ref, lr.url)
						break
					}
				}
				botExistsMetric := metricsClient.GetInt64Metric(metricBotExists, map[string]string{
					"repo":   lr.url,
					"branch": br.ref,
					"tryjob": job.name,
				})
				botExistsMetric.Update(botExists)
				newMetrics[botExistsMetric] = struct{}{}
			}
		}
	}
}

// Perform one iteration of supported branch metrics.
func cycle(ctx context.Context, repos []gitiles.GitilesRepo, oldMetrics map[metrics2.Int64Metric]struct{}, swarm swarmingv2.SwarmingV2Client, swarmingServer string, pools []string, metricsClient metrics2.Client) (map[metrics2.Int64Metric]struct{}, error) {
	// Fetch all bots and repo configs before mutating any metrics so transient
	// errors leave oldMetrics intact.
	monitoredPools := make(map[string]bool, len(pools))
	seenBotIDs := map[string]bool{}
	var uniqueBots []botDimensions
	var poolBots []botDimensions

	for _, pool := range pools {
		if monitoredPools[pool] {
			continue
		}
		monitoredPools[pool] = true
		b, err := swarmingv2.ListBotsForPool(ctx, swarm, pool)
		if err != nil {
			return nil, err
		}
		for _, bot := range b {
			if bot.Deleted {
				continue
			}
			bd := botDimensions{
				id:   bot.BotId,
				pool: pool,
				dims: swarmingv2.BotDimensionsToStringMap(bot.Dimensions),
			}
			poolBots = append(poolBots, bd)
			if !seenBotIDs[bot.BotId] {
				seenBotIDs[bot.BotId] = true
				uniqueBots = append(uniqueBots, bd)
			}
		}
	}

	loadedRepos := make([]*loadedRepo, 0, len(repos))
	mainTaskGroups := map[string]*mainTaskDimGroup{}
	for _, repo := range repos {
		lr, err := loadRepo(ctx, repo)
		if err != nil {
			return nil, err
		}
		loadedRepos = append(loadedRepos, lr)
		for dimsKey, g := range lr.mainGroups {
			existing, ok := mainTaskGroups[dimsKey]
			if !ok {
				mainTaskGroups[dimsKey] = &mainTaskDimGroup{
					parsedDims: g.parsedDims,
					taskCount:  len(g.taskNames),
				}
			} else {
				existing.taskCount += len(g.taskNames)
			}
		}
	}

	newMetrics := map[metrics2.Int64Metric]struct{}{}
	for _, lr := range loadedRepos {
		emitRepoMetrics(lr, metricsClient, newMetrics, uniqueBots, monitoredPools)
	}

	unmatchedBots := 0
	for _, bot := range poolBots {
		var matchingTasks int64
		for _, g := range mainTaskGroups {
			if botCanRunTask(bot.dims, g.parsedDims) {
				matchingTasks += int64(g.taskCount)
			}
		}
		if matchingTasks == 0 {
			unmatchedBots++
		}
		m := metricsClient.GetInt64Metric(metricMatchingMainBranchTasksForBot, map[string]string{
			"bot":      bot.id,
			"pool":     bot.pool,
			"swarming": swarmingServer,
		})
		m.Update(matchingTasks)
		newMetrics[m] = struct{}{}
	}
	if unmatchedBots > 0 {
		sklog.Infof("%d bot(s) matched zero main-branch tasks across %d configured repo(s)", unmatchedBots, len(loadedRepos))
	}

	// Delete unused old metrics.
	for m := range oldMetrics {
		if _, ok := newMetrics[m]; !ok {
			if err := m.Delete(); err != nil {
				sklog.Errorf("Failed to delete metric: %s", err)
				// Add the metric to newMetrics so that we'll
				// have the chance to delete it again on the
				// next cycle.
				newMetrics[m] = struct{}{}
			}
		}
	}
	return newMetrics, nil
}

// Start collecting metrics for supported branches.
func Start(ctx context.Context, repoUrls []string, client *http.Client, swarm swarmingv2.SwarmingV2Client, swarmingServer string, pools []string) {
	repos := make([]gitiles.GitilesRepo, 0, len(repoUrls))
	for _, repo := range repoUrls {
		r, err := gitiles.NewRepoWithClient(repo, client)
		if err != nil {
			sklog.Errorf("Failed to create gitiles repo for %s: %s", repo, err)
			continue
		}
		repos = append(repos, r)
	}
	lv := metrics2.NewLiveness("last_successful_supported_branches_update")
	oldMetrics := map[metrics2.Int64Metric]struct{}{}
	metricsClient := metrics2.GetDefaultClient()
	go util.RepeatCtx(ctx, 5*time.Minute, func(ctx context.Context) {
		newMetrics, err := cycle(ctx, repos, oldMetrics, swarm, swarmingServer, pools, metricsClient)
		if err == nil {
			lv.Reset()
			oldMetrics = newMetrics
		} else {
			sklog.Errorf("Failed to update supported branches metrics: %s", err)
		}
	})
}
