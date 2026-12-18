// Copyright 2022 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package conversion

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	"go.skia.org/infra/autoroll/go/config"
)

func TestSplitAndProcessPath(t *testing.T) {
	check := func(input, expectRelDir, expectBase string) {
		actualBase, actualRelDir := splitAndProcessPath(input)
		require.Equal(t, expectBase, actualBase)
		require.Equal(t, expectRelDir, actualRelDir)
	}
	check("path/to/roller.cfg", "path/to", "roller.cfg")
	check("path/to/generated/roller.cfg", "path/to", "roller.cfg")
	check("now/generated/in/middle/roller.cfg", "now/in/middle", "roller.cfg")
}

func TestConvertConfig_BigQueryProject(t *testing.T) {
	newCfg := func() *config.Config {
		return &config.Config{
			RollerName:        "test-roller",
			ParentDisplayName: "Chromium",
			OwnerPrimary:      "me",
			OwnerSecondary:    "you",
			ServiceAccount:    "chromium-autoroll@skia-public.iam.gserviceaccount.com",
			Kubernetes: &config.KubernetesConfig{
				Cpu:                          "0.1",
				Memory:                       "2Gi",
				ReadinessFailureThreshold:    10,
				ReadinessInitialDelaySeconds: 30,
				ReadinessPeriodSeconds:       30,
				Image:                        "gcr.io/skia-public/autoroll-be:latest",
			},
		}
	}

	t.Run("public cluster", func(t *testing.T) {
		for _, relPath := range []string{"./skia-infra-public/catapult-chromium.cfg", "skia-infra-public/catapult-chromium.cfg"} {
			dstDir := t.TempDir()
			require.NoError(t, ConvertConfig(context.Background(), newCfg(), relPath, dstDir))
			b, err := os.ReadFile(filepath.Join(dstDir, "skia-infra-public", "autoroll-be-catapult-chromium.yaml"))
			require.NoError(t, err)
			require.Contains(t, string(b), `- "--bigquery_project=skia-infra-public"`)
		}
	})

	t.Run("corp generated cluster", func(t *testing.T) {
		dstDir := t.TempDir()
		require.NoError(t, ConvertConfig(context.Background(), newCfg(), "./skia-infra-corp/generated/internal-roller.cfg", dstDir))
		b, err := os.ReadFile(filepath.Join(dstDir, "skia-infra-corp", "autoroll-be-internal-roller.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(b), `- "--bigquery_project=skia-infra-corp"`)
	})

	t.Run("disk and extra_flags override ordering", func(t *testing.T) {
		dstDir := t.TempDir()
		cfg := newCfg()
		cfg.Kubernetes.Disk = "50Gi"
		cfg.Kubernetes.ExtraFlags = []string{"--bigquery_project=override-project", "--other=1"}
		require.NoError(t, ConvertConfig(context.Background(), cfg, "./skia-infra-public/catapult-chromium.cfg", dstDir))
		b, err := os.ReadFile(filepath.Join(dstDir, "skia-infra-public", "autoroll-be-catapult-chromium.yaml"))
		require.NoError(t, err)
		require.Contains(t, string(b), strings.Join([]string{
			`            - "--workdir=/data"`,
			`            - "--bigquery_project=skia-infra-public"`,
			`            - "--bigquery_project=override-project"`,
			`            - "--other=1"`,
			`          ports:`,
		}, "\n"))
	})

	t.Run("non-cluster paths omit flag", func(t *testing.T) {
		cases := []struct {
			relPath  string
			outSub   string
			extraFlg []string
		}{
			{relPath: "other-roller.cfg", outSub: ""},
			{relPath: "./other-roller.cfg", outSub: ""},
			{relPath: "generated/other-roller.cfg", outSub: ""},
			{relPath: "other-roller.cfg", outSub: "", extraFlg: []string{"--other=1"}},
			{relPath: "path/to/other-roller.cfg", outSub: filepath.Join("path", "to")},
		}
		for _, tc := range cases {
			dstDir := t.TempDir()
			cfg := newCfg()
			cfg.Kubernetes.ExtraFlags = tc.extraFlg
			require.NoError(t, ConvertConfig(context.Background(), cfg, tc.relPath, dstDir))
			b, err := os.ReadFile(filepath.Join(dstDir, tc.outSub, "autoroll-be-other-roller.yaml"))
			require.NoError(t, err)
			require.NotContains(t, string(b), "--bigquery_project")
			if len(tc.extraFlg) > 0 {
				require.Contains(t, string(b), strings.Join([]string{
					`            - "--workdir=/tmp"`,
					`            - "--other=1"`,
					`          ports:`,
				}, "\n"))
			} else {
				require.Contains(t, string(b), "            - \"--workdir=/tmp\"\n          ports:")
			}
		}
	})
}

const fakeTmplContents = `
{{ define "roller" }}
config {
    roller_name:  "gen-roller-{{sanitize .Milestone.V8Branch}}-chromium-m{{.Milestone.Milestone}}"
    child_display_name:  "v8 {{.Milestone.V8Branch}}"
    parent_display_name:  "Chromium m{{.Milestone.Milestone}}"
    parent_waterfall:  "blah blah"
    owner_primary:  "me"
    owner_secondary:  "you"
    contacts:  "me@google.com"
    contacts:  "you@google.com"
    service_account:  "my-fake@account.com"
    reviewer:  "me@google.com"
    commit_msg:  {
        include_log:  true
        include_revision_count:  true
        built_in:  DEFAULT
    }
    gerrit:  {
        url:  "https://chromium-review.googlesource.com"
        project:  "chromium/src"
        config:  CHROMIUM_BOT_COMMIT
    }
    kubernetes:  {
        cpu:  "0.1"
        memory:  "2Gi"
        readiness_failure_threshold:  10
        readiness_initial_delay_seconds:  30
        readiness_period_seconds:  30
        image:  "gcr.io/skia-public/autoroll-be@sha256:e5b65806a089505d7b8e8351c01e50c10c2f941d4cd966cdc022a072391e4f0b"
    }
    parent_child_repo_manager:  {
        gitiles_parent:  {
            gitiles:  {
                branch:  "{{.Milestone.Ref}}"
                repo_url:  "https://chromium.googlesource.com/chromium/src.git"
            }
            dep:  {
                primary:  {
                    id:  "https://chromium.googlesource.com/v8/v8.git"
                    path:  "DEPS"
                }
            }
            gerrit:  {
                url:  "https://chromium-review.googlesource.com"
                project:  "chromium/src"
                config:  CHROMIUM_BOT_COMMIT
            }
        }
        gitiles_child:  {
            gitiles:  {
                branch:  "refs/heads/{{.Milestone.V8Branch}}-lkgr"
                repo_url:  "https://chromium.googlesource.com/v8/v8.git"
            }
        }
    }
}
{{ end }}

{{ range $index, $milestone := .Branches.ActiveMilestones }}
  {{ template "roller" map "Milestone" $milestone "Index" $index }}
{{ end }}
`
