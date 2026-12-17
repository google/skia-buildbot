// Copyright 2024 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package swarmingv2

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"go.chromium.org/luci/grpc/prpc"
	apipb "go.chromium.org/luci/swarming/proto/api_v2"
	"golang.org/x/oauth2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

func TestBotDimensionsToStringMap(t *testing.T) {
	input := []*apipb.StringListPair{
		{
			Key:   "os",
			Value: []string{"Linux"},
		},
		// Ensure that we handle multiple entries with the same key.
		{
			Key:   "os",
			Value: []string{"Debian", "Debian-13"},
		},
		{
			Key:   "gpu",
			Value: []string{"none"},
		},
	}
	expect := map[string][]string{
		"gpu": {"none"},
		"os": {
			"Linux",
			"Debian",
			"Debian-13",
		},
	}
	require.Equal(t, expect, BotDimensionsToStringMap(input))
}

func newTestSwarmingClient(t *testing.T, handler http.HandlerFunc) *WrappedClient {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	ts := oauth2.StaticTokenSource(&oauth2.Token{AccessToken: "fake-token"})
	prpcClient := defaultPRPCClient(ts, strings.TrimPrefix(srv.URL, "http://"))
	prpcClient.Options.Insecure = true
	return NewClient(prpcClient)
}

func TestDefaultPRPCClient_NonTransientPRPCErrorDoesNotRetry(t *testing.T) {
	tests := []struct {
		name       string
		httpStatus int
		grpcCode   codes.Code
		body       string
	}{
		{
			name:       "NotFound",
			httpStatus: http.StatusNotFound,
			grpcCode:   codes.NotFound,
			body:       "no such task",
		},
		{
			name:       "Unimplemented",
			httpStatus: http.StatusNotImplemented,
			grpcCode:   codes.Unimplemented,
			body:       "unimplemented",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var attempts atomic.Int32
			var gotAuth atomic.Value
			client := newTestSwarmingClient(t, func(w http.ResponseWriter, r *http.Request) {
				attempts.Add(1)
				gotAuth.Store(r.Header.Get("Authorization"))
				w.Header().Set(prpc.HeaderGRPCCode, strconv.Itoa(int(tc.grpcCode)))
				w.Header().Set("Content-Type", "text/plain")
				w.WriteHeader(tc.httpStatus)
				_, _ = w.Write([]byte(tc.body))
			})

			_, err := client.GetResult(context.Background(), &apipb.TaskIdWithPerfRequest{TaskId: "deadbeef"})
			require.Error(t, err)
			require.Equal(t, tc.grpcCode, status.Code(err))
			require.Equal(t, int32(1), attempts.Load())
			require.Equal(t, "Bearer fake-token", gotAuth.Load())
		})
	}
}

func TestDefaultPRPCClient_TransientPRPCErrorRetries(t *testing.T) {
	raw, err := proto.Marshal(&apipb.TaskResultResponse{TaskId: "abc123"})
	require.NoError(t, err)

	var attempts atomic.Int32
	client := newTestSwarmingClient(t, func(w http.ResponseWriter, r *http.Request) {
		if attempts.Add(1) == 1 {
			w.Header().Set(prpc.HeaderGRPCCode, strconv.Itoa(int(codes.Unavailable)))
			w.Header().Set("Content-Type", "text/plain")
			w.WriteHeader(http.StatusServiceUnavailable)
			_, _ = w.Write([]byte("try again"))
			return
		}
		w.Header().Set(prpc.HeaderGRPCCode, strconv.Itoa(int(codes.OK)))
		w.Header().Set("Content-Type", prpc.ContentTypePRPC)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write(raw)
	})

	res, err := client.GetResult(context.Background(), &apipb.TaskIdWithPerfRequest{TaskId: "abc123"})
	require.NoError(t, err)
	require.Equal(t, "abc123", res.TaskId)
	require.Equal(t, int32(2), attempts.Load())
}
