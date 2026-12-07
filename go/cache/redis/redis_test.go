// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package redis

import (
	"bufio"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/redis/go-redis/v9"
	"github.com/stretchr/testify/require"
)

// startMockRedisServer starts a minimal RESP TCP server that handles EXISTS commands
// using the provided in-memory key set.
func startMockRedisServer(t *testing.T, existingKeys map[string]bool) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)

	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			conn, err := ln.Accept()
			if err != nil {
				return
			}
			wg.Add(1)
			go func(c net.Conn) {
				defer wg.Done()
				handleMockRedisConn(c, existingKeys)
			}(conn)
		}
	}()

	t.Cleanup(func() {
		_ = ln.Close()
		wg.Wait()
	})
	return ln.Addr().String()
}

func handleMockRedisConn(conn net.Conn, existingKeys map[string]bool) {
	defer func() { _ = conn.Close() }()
	r := bufio.NewReader(conn)
	for {
		args, err := readRESPArray(r)
		if err != nil || len(args) == 0 {
			return
		}
		switch strings.ToUpper(args[0]) {
		case "EXISTS":
			count := 0
			for _, k := range args[1:] {
				if existingKeys[k] {
					count++
				}
			}
			_, _ = fmt.Fprintf(conn, ":%d\r\n", count)
		case "CLIENT":
			// Defensive handler in case go-redis sends CLIENT commands.
			_, _ = conn.Write([]byte("+OK\r\n"))
		case "HELLO":
			_, _ = conn.Write([]byte("-ERR unknown command 'HELLO'\r\n"))
		default:
			_, _ = conn.Write([]byte("-ERR unsupported\r\n"))
		}
	}
}

func readRESPArray(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(line, "\r\n")
	if !strings.HasPrefix(line, "*") {
		return nil, fmt.Errorf("expected array, got %q", line)
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid array length %q: %v", line, err)
	}
	args := make([]string, 0, n)
	for i := 0; i < n; i++ {
		lenLine, err := r.ReadString('\n')
		if err != nil {
			return nil, err
		}
		lenLine = strings.TrimSuffix(lenLine, "\r\n")
		if !strings.HasPrefix(lenLine, "$") {
			return nil, fmt.Errorf("expected bulk string, got %q", lenLine)
		}
		sz, err := strconv.Atoi(lenLine[1:])
		if err != nil || sz < 0 {
			return nil, fmt.Errorf("invalid bulk length %q: %v", lenLine, err)
		}
		buf := make([]byte, sz+2)
		if _, err := io.ReadFull(r, buf); err != nil {
			return nil, err
		}
		args = append(args, string(buf[:sz]))
	}
	return args, nil
}

func TestRedisCache_Exists_KeyPresent_ReturnsTrue(t *testing.T) {
	addr := startMockRedisServer(t, map[string]bool{
		"present-key": true,
	})
	rc := &redisCache{
		redisClient: redis.NewClient(&redis.Options{
			Addr:             addr,
			DisableIndentity: true,
		}),
	}
	t.Cleanup(func() { _ = rc.redisClient.Close() })

	require.True(t, rc.Exists("present-key"))
}

func TestRedisCache_Exists_KeyMissing_ReturnsFalse(t *testing.T) {
	addr := startMockRedisServer(t, map[string]bool{
		"present-key": true,
	})
	rc := &redisCache{
		redisClient: redis.NewClient(&redis.Options{
			Addr:             addr,
			DisableIndentity: true,
		}),
	}
	t.Cleanup(func() { _ = rc.redisClient.Close() })

	require.False(t, rc.Exists("missing-key"))
}

func TestRedisCache_Exists_Unreachable_ReturnsFalse(t *testing.T) {
	closedLn, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	closedAddr := closedLn.Addr().String()
	require.NoError(t, closedLn.Close())

	unreachable := &redisCache{
		redisClient: redis.NewClient(&redis.Options{
			Addr:             closedAddr,
			DisableIndentity: true,
		}),
	}
	t.Cleanup(func() { _ = unreachable.redisClient.Close() })
	require.False(t, unreachable.Exists("present-key"))
}
