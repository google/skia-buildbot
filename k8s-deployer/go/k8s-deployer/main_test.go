// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"bytes"
	"encoding/json"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/oauth2"
	clientauthenticationv1 "k8s.io/client-go/pkg/apis/clientauthentication/v1"
	"k8s.io/client-go/tools/clientcmd"
	clientcmdapi "k8s.io/client-go/tools/clientcmd/api"
)

func TestWriteKubeconfig_ValidExecConfigWithCA(t *testing.T) {
	dir := t.TempDir()
	caPath := filepath.Join(dir, "ca.crt")
	require.NoError(t, os.WriteFile(caPath, []byte("fake-ca"), 0600))

	p, err := writeKubeconfig(dir, "https://172.16.200.18:443", caPath, "/usr/local/bin/k8s-deployer")
	require.NoError(t, err)

	fi, err := os.Stat(p)
	require.NoError(t, err)
	require.Equal(t, os.FileMode(0600), fi.Mode().Perm())

	b, err := os.ReadFile(p)
	require.NoError(t, err)

	cfg, err := clientcmd.Load(b)
	require.NoError(t, err)
	require.Equal(t, "default", cfg.CurrentContext)

	require.Len(t, cfg.Clusters, 1)
	cluster := cfg.Clusters["cluster"]
	require.NotNil(t, cluster)
	require.Equal(t, "https://172.16.200.18:443", cluster.Server)
	require.Equal(t, caPath, cluster.CertificateAuthority)

	require.Len(t, cfg.AuthInfos, 1)
	authInfo := cfg.AuthInfos["k8s-deployer"]
	require.NotNil(t, authInfo)
	require.Empty(t, authInfo.Token)
	require.NotNil(t, authInfo.Exec)
	require.Equal(t, "client.authentication.k8s.io/v1", authInfo.Exec.APIVersion)
	require.Equal(t, "/usr/local/bin/k8s-deployer", authInfo.Exec.Command)
	require.Equal(t, []string{printExecCredentialFlag}, authInfo.Exec.Args)
	require.Equal(t, clientcmdapi.NeverExecInteractiveMode, authInfo.Exec.InteractiveMode)

	require.Len(t, cfg.Contexts, 1)
	ctx := cfg.Contexts["default"]
	require.NotNil(t, ctx)
	require.Equal(t, "cluster", ctx.Cluster)
	require.Equal(t, "k8s-deployer", ctx.AuthInfo)

	restCfg, err := clientcmd.NewDefaultClientConfig(*cfg, &clientcmd.ConfigOverrides{}).ClientConfig()
	require.NoError(t, err)
	require.NotNil(t, restCfg.ExecProvider)
	require.Equal(t, "/usr/local/bin/k8s-deployer", restCfg.ExecProvider.Command)
	require.Equal(t, []string{printExecCredentialFlag}, restCfg.ExecProvider.Args)
}

func TestWriteKubeconfig_EmptyExecPath_ReturnsError(t *testing.T) {
	_, err := writeKubeconfig(t.TempDir(), "https://1.2.3.4", "/ca.crt", "")
	require.ErrorContains(t, err, "execPath is required")
}

func TestWriteExecCredential_ValidTokenWithExpiry(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	ts := oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "fake-token",
		Expiry:      now.Add(55 * time.Minute),
	})

	var buf bytes.Buffer
	err := writeExecCredential(&buf, ts, func() time.Time { return now })
	require.NoError(t, err)

	var cred clientauthenticationv1.ExecCredential
	require.NoError(t, json.Unmarshal(buf.Bytes(), &cred))
	require.Equal(t, "client.authentication.k8s.io/v1", cred.APIVersion)
	require.Equal(t, "ExecCredential", cred.Kind)
	require.NotNil(t, cred.Status)
	require.Equal(t, "fake-token", cred.Status.Token)
	require.NotNil(t, cred.Status.ExpirationTimestamp)
	require.Equal(t, now.Add(55*time.Minute-execCredentialExpiryMargin), cred.Status.ExpirationTimestamp.Time.UTC())

	var raw struct {
		Status struct {
			ExpirationTimestamp string `json:"expirationTimestamp"`
		} `json:"status"`
	}
	require.NoError(t, json.Unmarshal(buf.Bytes(), &raw))
	require.Equal(t, "2026-11-25T10:53:00Z", raw.Status.ExpirationTimestamp)
	_, err = time.Parse(time.RFC3339, raw.Status.ExpirationTimestamp)
	require.NoError(t, err)
}

func TestWriteExecCredential_ShortRemainingLifetime_ClampsToHalf(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	ts := oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "fake-token",
		Expiry:      now.Add(1 * time.Minute),
	})

	var buf bytes.Buffer
	err := writeExecCredential(&buf, ts, func() time.Time { return now })
	require.NoError(t, err)

	var cred clientauthenticationv1.ExecCredential
	require.NoError(t, json.Unmarshal(buf.Bytes(), &cred))
	require.NotNil(t, cred.Status)
	require.NotNil(t, cred.Status.ExpirationTimestamp)
	require.Equal(t, now.Add(30*time.Second), cred.Status.ExpirationTimestamp.Time.UTC())
}

func TestWriteExecCredential_AlreadyExpiredToken(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	expiry := now.Add(-10 * time.Second)
	ts := oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "fake-token",
		Expiry:      expiry,
	})

	var buf bytes.Buffer
	err := writeExecCredential(&buf, ts, func() time.Time { return now })
	require.NoError(t, err)

	var cred clientauthenticationv1.ExecCredential
	require.NoError(t, json.Unmarshal(buf.Bytes(), &cred))
	require.NotNil(t, cred.Status)
	require.NotNil(t, cred.Status.ExpirationTimestamp)
	require.Equal(t, expiry, cred.Status.ExpirationTimestamp.Time.UTC())
}

func TestWriteExecCredential_ZeroExpiry_OmitsExpirationTimestamp(t *testing.T) {
	now := time.Date(2026, 11, 25, 10, 0, 0, 0, time.UTC)
	ts := oauth2.StaticTokenSource(&oauth2.Token{
		AccessToken: "fake-token",
	})

	var buf bytes.Buffer
	err := writeExecCredential(&buf, ts, func() time.Time { return now })
	require.NoError(t, err)

	var raw map[string]any
	require.NoError(t, json.Unmarshal(buf.Bytes(), &raw))
	status, ok := raw["status"].(map[string]any)
	require.True(t, ok)
	_, hasExp := status["expirationTimestamp"]
	require.False(t, hasExp)
}

func TestWriteExecCredential_TokenError_ReturnsError(t *testing.T) {
	var buf bytes.Buffer
	err := writeExecCredential(&buf, errTokenSource{}, time.Now)
	require.Error(t, err)
	require.Empty(t, buf.Bytes())
}

func TestWriteExecCredential_EmptyToken_ReturnsError(t *testing.T) {
	var buf bytes.Buffer
	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: ""})
	err := writeExecCredential(&buf, ts, time.Now)
	require.ErrorContains(t, err, "empty access token")
	require.Empty(t, buf.Bytes())
}

type errTokenSource struct{}

func (errTokenSource) Token() (*oauth2.Token, error) {
	return nil, os.ErrPermission
}
