// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

/*
	build-images is used for building Skia Infrastructure Docker images using
	Bazel or repository Docker build scripts. It is intended to run inside of
	Louhi as part of a CD pipeline.

	It also enforces automated freeze procedures: it checks for the existence
	of a specified freeze file (--freeze-file) in the locally checked-out
	repository. If the freeze file is present, the build skips building images
	and writes an empty build-images.json, causing update-references to exit
	cleanly as a no-op.
*/

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/cenkalti/backoff/v4"
	"github.com/urfave/cli/v2"
	"golang.org/x/oauth2"

	"go.skia.org/infra/cd/go/cd"
	"go.skia.org/infra/go/docker"
	"go.skia.org/infra/go/exec"
	"go.skia.org/infra/go/gerrit"
	"go.skia.org/infra/go/git"
	"go.skia.org/infra/go/gitauth"
	"go.skia.org/infra/go/httputils"
	"go.skia.org/infra/go/skerr"
	"go.skia.org/infra/go/sklog"
	"go.skia.org/infra/go/util"
	"go.skia.org/infra/task_driver/go/lib/git_steps"
	"go.skia.org/infra/task_driver/go/lib/louhi"
	"go.skia.org/infra/task_driver/go/td"
)

const (
	flagAppName             = "app-name"
	flagBackupReviewer      = "backup-reviewer"
	flagBuild               = "build"
	flagBuildDir            = "build-dir"
	flagBuildScript         = "build-script"
	flagCommit              = "commit"
	flagCommitBodyFile      = "commit-body-file"
	flagCommitSubject       = "commit-subject"
	flagConfig              = "config"
	flagDedupTopic          = "dedup-topic"
	flagEmail               = "email"
	flagExtraBazelArg       = "extra-bazel-arg"
	flagFreezeFile          = "freeze-file"
	flagImagePath           = "image-path"
	flagLouhiExecutionID    = "louhi-execution-id"
	flagLouhiFlowName       = "louhi-flow-name"
	flagLouhiProjectID      = "louhi-project-id"
	flagLouhiPubSubProject  = "louhi-pubsub-project"
	flagLouhiStage          = "louhi-stage"
	flagRepo                = "repo"
	flagRetryMaxElapsedTime = "retry-max-elapsed-time"
	flagReviewer            = "reviewer"
	flagSourceRepo          = "source-repo"
	flagSourceCommit        = "source-commit"
	flagTarget              = "target"
	flagTDProjectID         = "td-project-id"
	flagTDURL               = "td-url"
	flagUser                = "user"
	flagWorkspace           = "workspace"
)

func buildRunOptions(ctx *cli.Context) (td.RunOptions, error) {
	tdProjectID := strings.TrimSpace(ctx.String(flagTDProjectID))
	stageName := strings.TrimSpace(ctx.String(flagLouhiStage))
	if stageName == "" {
		stageName = fmt.Sprintf("build-images %s", ctx.Command.Name)
	}
	if tdProjectID == "" {
		return td.RunOptions{
			TaskName: stageName,
			Output:   "-",
			Properties: &td.RunProperties{
				Local: true,
			},
		}, nil
	}

	return louhi.BuildStageRunOptions(louhi.StageRunOptions{
		ProjectID:      tdProjectID,
		ExecutionID:    ctx.String(flagLouhiExecutionID),
		LouhiProjectID: ctx.String(flagLouhiProjectID),
		FlowName:       ctx.String(flagLouhiFlowName),
		StageName:      stageName,
	})
}

func actionAsTaskDriver(fn cli.ActionFunc) cli.ActionFunc {
	return func(ctx *cli.Context) error {
		maxElapsedTime := ctx.Duration(flagRetryMaxElapsedTime)
		if maxElapsedTime < 0 {
			return skerr.Fmt("--%s must be non-negative, got %s", flagRetryMaxElapsedTime, maxElapsedTime)
		}

		opts, err := buildRunOptions(ctx)
		if err != nil {
			return err
		}
		tdCtx, err := td.StartRunWithOptions(ctx.Context, opts)
		if err != nil {
			return skerr.Wrap(err)
		}
		defer td.EndRun(tdCtx)

		if opts.ProjectID != "" {
			if tdURL := strings.TrimRight(strings.TrimSpace(ctx.String(flagTDURL)), "/"); tdURL != "" {
				sklog.Infof("Task Driver URL: %s/td/%s", tdURL, opts.TaskID)
			}
		}

		// Wrap ctx before exec.WithRetryContext so backoff.Permanent is evaluated
		// inside the retry loop rather than outside it.
		tdCtx = withPermanentNoNewChanges(tdCtx)

		// Enable retries with backoff for all commands.
		tdCtx = exec.WithRetryContext(tdCtx, &backoff.ExponentialBackOff{
			InitialInterval:     5 * time.Second,
			RandomizationFactor: 0.5,
			Multiplier:          2,
			MaxInterval:         time.Minute,
			MaxElapsedTime:      maxElapsedTime,
			Stop:                backoff.Stop,
			Clock:               backoff.SystemClock,
		})
		ctx.Context = tdCtx

		if err := fn(ctx); err != nil {
			return td.FailStep(tdCtx, err)
		}
		return nil
	}
}

func newApp() *cli.App {
	commonFlags := func() []cli.Flag {
		return []cli.Flag{
			&cli.StringFlag{
				Name:     flagLouhiExecutionID,
				Usage:    "Execution ID of the Louhi flow.",
				Required: false,
			},
			&cli.StringFlag{
				Name:     flagLouhiProjectID,
				Usage:    "Louhi project ID used for linking back to the Louhi execution.",
				Required: false,
			},
			&cli.StringFlag{
				Name:     flagLouhiFlowName,
				Usage:    "Louhi flow name displayed on the Task Driver run.",
				Required: false,
			},
			&cli.StringFlag{
				Name:     flagLouhiStage,
				Usage:    "Louhi stage name used as this stage's Task Driver step name. Defaults to the subcommand name.",
				Required: false,
			},
			&cli.StringFlag{
				Name:     flagTDProjectID,
				Usage:    "GCP project ID for uploading Task Driver logs to Cloud Logging. If empty, runs locally only.",
				Required: false,
			},
			&cli.StringFlag{
				Name:     flagTDURL,
				Usage:    "Optional base URL of the Task Driver UI used to log a clickable link when Cloud Logging is enabled.",
				Required: false,
			},
			&cli.DurationFlag{
				Name:  flagRetryMaxElapsedTime,
				Value: 15 * time.Minute,
				Usage: "Maximum elapsed time for retrying failed commands (0 disables the limit).",
			},
		}
	}

	// Register shared flags on each subcommand rather than cli.App.Flags so all
	// flags are consistently placed after the subcommand name.
	return &cli.App{
		Name:        "build-images",
		Description: `build-images is used for building Skia Infrastructure Docker images using Bazel or repository Docker build scripts. It is intended to run inside of Louhi as part of a CD pipeline.`,
		Commands: []*cli.Command{
			{
				Name:        "build-bazel",
				Aliases:     []string{"build"},
				Description: "Build Docker images using Bazel.",
				Usage:       "build-images build-bazel <options>",
				Flags: append([]cli.Flag{
					&cli.StringFlag{
						Name:     flagCommit,
						Usage:    "Commit at which to build the image(s).",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagFreezeFile,
						Usage:    "File path in the repository to check. If it exists at the commit, image building is skipped.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagRepo,
						Usage:    "URL of the repo to update.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagWorkspace,
						Usage:    "Path to Louhi workspace.",
						Required: true,
					},
					&cli.StringSliceFlag{
						Name:     flagTarget,
						Usage:    "Bazel target + image path pairs in the form \"//bazel-package:bazel-target:gcr.io/image/path\".",
						Required: true,
					},
					&cli.MultiStringFlag{
						Target: &cli.StringSliceFlag{
							Name:  flagExtraBazelArg,
							Usage: "Extra argument(s) to pass to Bazel.",
						},
					},
					&cli.StringFlag{
						Name:     flagSourceCommit,
						Usage:    "Commit hash which triggered the build.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagSourceRepo,
						Usage:    "URL of the repo which triggered the build.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagUser,
						Usage:    "User name to attribute the build.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagEmail,
						Usage:    "Email address to attribute the build.",
						Required: true,
					},
				}, commonFlags()...),
				Action: actionAsTaskDriver(func(ctx *cli.Context) error {
					return buildBazel(ctx.Context, ctx.String(flagCommit), ctx.String(flagRepo), ctx.String(flagWorkspace), ctx.String(flagUser), ctx.String(flagEmail), ctx.StringSlice(flagTarget), ctx.StringSlice(flagExtraBazelArg), ctx.String(flagFreezeFile))
				}),
			},
			{
				Name:        "build-docker",
				Description: "Build a Docker image using a repository build script.",
				Usage:       "build-images build-docker <options>",
				Flags: append([]cli.Flag{
					&cli.StringFlag{
						Name:     flagAppName,
						Usage:    "Local Docker image name produced by the build script.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagBuildDir,
						Usage:    "Directory inside the repository containing the build script.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagBuildScript,
						Usage:    "Build script to execute within --build-dir.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagCommit,
						Usage:    "Commit at which to build the image.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagFreezeFile,
						Usage:    "File path in the repository to check. If it exists at the commit, image building is skipped.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagImagePath,
						Usage:    "Destination image path, e.g. \"gcr.io/skia-public/jsfiddle-final\".",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagRepo,
						Usage:    "URL of the repo containing the build script.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagWorkspace,
						Usage:    "Path to Louhi workspace.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagUser,
						Usage:    "User name to attribute the build.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagEmail,
						Usage:    "Email address to attribute the build.",
						Required: true,
					},
				}, commonFlags()...),
				Action: actionAsTaskDriver(func(ctx *cli.Context) error {
					return buildDocker(ctx.Context, ctx.String(flagCommit), ctx.String(flagRepo), ctx.String(flagWorkspace), ctx.String(flagUser), ctx.String(flagEmail), ctx.String(flagBuildDir), ctx.String(flagBuildScript), ctx.String(flagAppName), ctx.String(flagImagePath), ctx.String(flagFreezeFile))
				}),
			},
			{
				Name:        "run",
				Description: "Build Docker images defined in an in-repo CD build config file.",
				Usage:       "build-images run <options>",
				Flags: append([]cli.Flag{
					&cli.StringFlag{
						Name:     flagCommit,
						Usage:    "Commit at which to read the build config and build the image(s).",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagRepo,
						Usage:    "URL of the repository containing the build config and build targets.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagWorkspace,
						Usage:    "Path to Louhi workspace.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagConfig,
						Usage:    "Repository-relative path to the CD builds YAML config file.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagBuild,
						Usage:    "Build name from the config file to run.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagUser,
						Usage:    "User name to attribute the build.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagEmail,
						Usage:    "Email address to attribute the build.",
						Required: true,
					},
				}, commonFlags()...),
				Action: actionAsTaskDriver(func(ctx *cli.Context) error {
					return runBuild(ctx.Context, ctx.String(flagCommit), ctx.String(flagRepo), ctx.String(flagWorkspace), ctx.String(flagUser), ctx.String(flagEmail), ctx.String(flagConfig), ctx.String(flagBuild))
				}),
			},
			{
				Name:        "update-references",
				Description: "Update references to the images we built.",
				Usage:       "update-references <options>",
				Flags: append([]cli.Flag{
					&cli.StringFlag{
						Name:     flagRepo,
						Usage:    "Repository URL to update. If empty, uses update_refs_in_repo from build-images.json.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagWorkspace,
						Usage:    "Path to Louhi workspace.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagUser,
						Usage:    "User name to attribute the build.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagEmail,
						Usage:    "Email address to attribute the build.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagLouhiPubSubProject,
						Usage:    "GCP project used for sending Louhi pub/sub notifications.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagSourceCommit,
						Usage:    "Commit hash which triggered the build.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagSourceRepo,
						Usage:    "URL of the repo which triggered the build.",
						Required: false,
					},
				}, commonFlags()...),
				Action: actionAsTaskDriver(func(ctx *cli.Context) error {
					dc, err := docker.NewClient(ctx.Context)
					if err != nil {
						return skerr.Wrap(err)
					}
					return updateRefs(ctx.Context, dc, strings.TrimSpace(ctx.String(flagRepo)), ctx.String(flagWorkspace), ctx.String(flagEmail), strings.TrimSpace(ctx.String(flagLouhiPubSubProject)), strings.TrimSpace(ctx.String(flagLouhiExecutionID)), ctx.String(flagSourceRepo), ctx.String(flagSourceCommit))
				}),
			},
			{
				Name:        "upload-cl",
				Description: "Upload a CL with any changes in the local checkout.",
				Usage:       "upload-cl <options>",
				Flags: append([]cli.Flag{
					&cli.StringFlag{
						Name:     flagCommitSubject,
						Usage:    "Commit message subject line.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagLouhiPubSubProject,
						Usage:    "GCP project used for sending Louhi pub/sub notifications.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagSourceCommit,
						Usage:    "Commit hash which triggered the build.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagSourceRepo,
						Usage:    "URL of the repo which triggered the build.",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagEmail,
						Usage:    "Email address to attribute the build.",
						Required: true,
					},
					&cli.StringFlag{
						Name:     flagCommitBodyFile,
						Usage:    "Path to a file whose contents are appended to the commit message body.",
						Required: false,
					},
					&cli.StringSliceFlag{
						Name:     flagReviewer,
						Usage:    "Reviewer email address or rotation URL (repeatable).",
						Required: false,
					},
					&cli.StringSliceFlag{
						Name:     flagBackupReviewer,
						Usage:    "Fallback reviewer email address when rotation lookup fails or returns nobody (repeatable).",
						Required: false,
					},
					&cli.StringFlag{
						Name:     flagDedupTopic,
						Usage:    "Optional Gerrit topic used to reuse the newest open CL in the topic and abandon extra open duplicates.",
						Required: false,
					},
				}, commonFlags()...),
				Action: actionAsTaskDriver(func(ctx *cli.Context) error {
					dedupTopic := ctx.String(flagDedupTopic)
					if err := cd.ValidateDedupTopic(dedupTopic); err != nil {
						return err
					}
					cwd, err := os.Getwd()
					if err != nil {
						return skerr.Wrap(err)
					}
					var commitBody string
					if bodyFile := ctx.String(flagCommitBodyFile); bodyFile != "" {
						b, err := os.ReadFile(bodyFile)
						if err != nil {
							return skerr.Wrapf(err, "reading --commit-body-file %s", bodyFile)
						}
						commitBody = string(b)
					}
					pushTarget, err := cd.ResolveReviewersPushTarget(httputils.NewTimeoutClient(), ctx.StringSlice(flagReviewer), ctx.StringSlice(flagBackupReviewer))
					if err != nil {
						return err
					}
					ts, err := initGitAuth(ctx.Context, ctx.String(flagEmail))
					if err != nil {
						return err
					}
					dedup, err := newCLDedupOptions(ctx.Context, cwd, ts, dedupTopic)
					if err != nil {
						return err
					}
					return cd.MaybeUploadCL(ctx.Context, cwd, ctx.String(flagCommitSubject), commitBody, ctx.String(flagSourceRepo), ctx.String(flagSourceCommit), strings.TrimSpace(ctx.String(flagLouhiPubSubProject)), strings.TrimSpace(ctx.String(flagLouhiExecutionID)), pushTarget, dedup)
				}),
			},
		},
		Usage: "build-images <subcommand>",
	}
}

func main() {
	if err := newApp().RunContext(context.Background(), os.Args); err != nil {
		sklog.Fatal(err)
	}
}

func initGitAuth(ctx context.Context, email string) (oauth2.TokenSource, error) {
	ts, err := git_steps.Init(ctx, true)
	if err != nil {
		return nil, err
	}
	if _, err := gitauth.New(ctx, ts, "/tmp/.gitcookies", true, email); err != nil {
		return nil, err
	}
	return ts, nil
}

const (
	// buildImagesJSONFile persists information about the images built by this
	// program between invocations. This is necessary because the push to the
	// image repository must be performed using the built-in Louhi stage in
	// order to create the attestation which can be used to verify the image.
	// After that is done, we invoke build-images again to obtain the sha256
	// sum for each image (which can only be done after the push) and update
	// the image references in Git.
	buildImagesJSONFile = "build-images.json"
)

// buildImagesJSON describes the structure of buildImagesJSONFile.
type buildImagesJSON struct {
	Images           []*SingleImageInfo `json:"images"`
	UpdateRefsInRepo string             `json:"update_refs_in_repo,omitempty"`
}

type SingleImageInfo struct {
	Image string `json:"image"`
	Tag   string `json:"tag"`
}

// readBuildImagesJSON reads the buildImagesJSONFile.
func readBuildImagesJSON(ctx context.Context, workspace string) (*buildImagesJSON, error) {
	ctx = td.StartStep(ctx, td.Props(fmt.Sprintf("Read %s", buildImagesJSONFile)))
	defer td.EndStep(ctx)

	f := filepath.Join(workspace, buildImagesJSONFile)
	var imageInfo buildImagesJSON
	if err := util.WithReadFile(f, func(r io.Reader) error {
		return json.NewDecoder(r).Decode(&imageInfo)
	}); err != nil {
		return nil, td.FailStep(ctx, err)
	}
	return &imageInfo, nil
}

// writeBuildImagesJSON writes the buildImagesJSONFile.
func writeBuildImagesJSON(ctx context.Context, workspace string, imageInfo *buildImagesJSON) error {
	ctx = td.StartStep(ctx, td.Props(fmt.Sprintf("Write %s", buildImagesJSONFile)))
	defer td.EndStep(ctx)

	f := filepath.Join(workspace, buildImagesJSONFile)
	if err := util.WithWriteFile(f, func(w io.Writer) error {
		return json.NewEncoder(w).Encode(imageInfo)
	}); err != nil {
		return td.FailStep(ctx, err)
	}
	return nil
}

// shallowClone creates a shallow clone of the given repo at the given commit.
// Returns the location of the checkout or any error which occurred.
func shallowClone(ctx context.Context, repoURL, commit string) (string, error) {
	ctx = td.StartStep(ctx, td.Props("Clone"))
	defer td.EndStep(ctx)

	checkoutDir, err := os.MkdirTemp("", "")
	if err != nil {
		return "", td.FailStep(ctx, err)
	}
	git, err := git.Executable(ctx)
	if err != nil {
		return "", td.FailStep(ctx, err)
	}
	if _, err := exec.RunCwd(ctx, checkoutDir, git, "init"); err != nil {
		return "", td.FailStep(ctx, err)
	}
	if _, err := exec.RunCwd(ctx, checkoutDir, git, "remote", "add", "origin", repoURL); err != nil {
		return "", td.FailStep(ctx, err)
	}
	if _, err := exec.RunCwd(ctx, checkoutDir, git, "fetch", "--depth=1", "origin", commit); err != nil {
		return "", td.FailStep(ctx, err)
	}
	if _, err := exec.RunCwd(ctx, checkoutDir, git, "checkout", "FETCH_HEAD"); err != nil {
		return "", td.FailStep(ctx, err)
	}
	return checkoutDir, nil
}

type syncedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *syncedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *syncedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// withPermanentNoNewChanges marks Gerrit's "(no new changes)" git push
// rejection as a permanent backoff error so exec.WithRetryContext does not
// retry an already-up-to-date CL for 15 minutes.
func withPermanentNoNewChanges(ctx context.Context) context.Context {
	parent := exec.GetRunFn(ctx)
	return exec.NewContext(ctx, func(ctx context.Context, c *exec.Command) error {
		if len(c.Args) == 0 || c.Args[0] != "push" {
			return parent(ctx, c)
		}
		var buf syncedBuffer
		cmdCopy := *c
		if cmdCopy.CombinedOutput != nil {
			cmdCopy.CombinedOutput = io.MultiWriter(cmdCopy.CombinedOutput, &buf)
		} else {
			cmdCopy.CombinedOutput = &buf
		}
		err := parent(ctx, &cmdCopy)
		if err != nil && cd.IsNoNewChangesPushError(buf.String(), err) {
			return backoff.Permanent(err)
		}
		return err
	})
}

func newCLDedupOptions(ctx context.Context, checkoutDir string, ts oauth2.TokenSource, dedupTopic string) (*cd.CLDedupOptions, error) {
	if dedupTopic == "" {
		return nil, nil
	}
	gitExec, err := git.Executable(ctx)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	remoteURL, err := exec.RunCwd(ctx, checkoutDir, gitExec, "remote", "get-url", git.DefaultRemote)
	if err != nil {
		return nil, skerr.Wrapf(err, "getting %q remote URL", git.DefaultRemote)
	}
	gerritURL, project, err := cd.ParseGerritRepoURL(remoteURL)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	// Omit With2xxOnly because go/gerrit inspects non-2xx HTTP status codes
	// and response bodies directly.
	httpClient := httputils.DefaultClientConfig().WithTokenSource(ts).Client()
	gerritClient, err := gerrit.NewGerrit(gerritURL, httpClient)
	if err != nil {
		return nil, skerr.Wrap(err)
	}
	return &cd.CLDedupOptions{
		Gerrit:  gerritClient,
		Owner:   "self",
		Project: project,
		Topic:   dedupTopic,
	}, nil
}
