// Copyright 2023 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package bot_configs

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestGetBotConfig verifies if GetBotConfig will
// return an error or not if the config was not found
func TestGetBotConfig(t *testing.T) {
	for i, test := range []struct {
		name          string
		bot           string
		externalOnly  bool
		expectedError bool
	}{
		{
			name:          "external bot",
			bot:           "win-10-perf",
			externalOnly:  true,
			expectedError: false,
		},
		{
			name:          "internal bot not found with external only data",
			bot:           "mac-m3-pro-perf-cbb",
			externalOnly:  true,
			expectedError: true,
		},
		{
			name:          "internal bot found with internal data",
			bot:           "mac-m3-pro-perf-cbb",
			externalOnly:  false,
			expectedError: false,
		},
		{
			name:          "completely made up bot",
			bot:           "the-cake-is-a-lie",
			externalOnly:  false,
			expectedError: true,
		},
	} {
		t.Run(fmt.Sprintf("[%d] %s", i, test.name), func(t *testing.T) {
			bot, err := GetBotConfig(test.bot, test.externalOnly)
			if test.expectedError {
				assert.Error(t, err)
			} else {
				require.NoError(t, err)
				assert.NotEmpty(t, bot.Browser)
			}
		})
	}
}

func TestValidateBotConfigs(t *testing.T) {
	assert.NoError(t, validate())
}

func TestGetBotConfig_AliasedBuilder_CorrectReference(t *testing.T) {
	cfg, err := GetBotConfig("Win 10 Perf", true)
	require.NoError(t, err)
	assert.Equal(t, "win-10-perf", cfg.Bot)
}

func TestGetBotConfig_WinDellPro16PerfCbb(t *testing.T) {
	_, err := GetBotConfig("win-dell-pro-16-perf-cbb", true)
	require.Error(t, err)

	cfg, err := GetBotConfig("win-dell-pro-16-perf-cbb", false)
	require.NoError(t, err)
	assert.Equal(t, "release", cfg.Browser)
	assert.Equal(t, "luci.chrome.try", cfg.Bucket)
	assert.Equal(t, "Win x64 Builder Perf", cfg.Builder)
	assert.Equal(t, "chromium", cfg.Repo)
	assert.Equal(t, "https://chrome-swarming.appspot.com", cfg.SwarmingServer)
	assert.Equal(t, []map[string]string{
		{"key": "pool", "value": "chrome.tests.pinpoint-cbb"},
		{"key": "synthetic_product_name", "value": "Dell Pro 16 PC16250 (Dell Inc.)"},
		{"key": "os", "value": "Windows-11"},
	}, cfg.Dimensions)
}
