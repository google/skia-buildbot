// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

package main

import (
	"testing"

	"golang.org/x/sys/unix"
)

func TestIsAllowedExec(t *testing.T) {
	testCases := []struct {
		name     string
		binary   string
		args     []string
		envp     []string
		expected bool
	}{
		{
			name:     "Legitimate clang command",
			binary:   "/usr/bin/clang",
			args:     []string{"clang", "-o", "/tmp/fiddle", "main.cpp"},
			envp:     []string{"PATH=/usr/bin", "HOME=/tmp"},
			expected: true,
		},
		{
			name:     "Blocked: LD_PRELOAD",
			binary:   "/usr/bin/clang",
			args:     []string{"clang", "-o", "/tmp/fiddle", "main.cpp"},
			envp:     []string{"LD_PRELOAD=/tmp/malicious.so"},
			expected: false,
		},
		{
			name:     "Blocked: LD_LIBRARY_PATH",
			binary:   "/usr/bin/clang",
			args:     []string{"clang", "-o", "/tmp/fiddle", "main.cpp"},
			envp:     []string{"LD_LIBRARY_PATH=/tmp"},
			expected: false,
		},
		{
			name:     "Blocked: PYTHONHOME",
			binary:   "/usr/bin/clang",
			args:     []string{"clang", "-o", "/tmp/fiddle", "main.cpp"},
			envp:     []string{"PYTHONHOME=/tmp"},
			expected: false,
		},
		{
			name:     "Blocked: Dangerous compiler flag",
			binary:   "/usr/bin/clang",
			args:     []string{"clang", "-fplugin=malicious.so", "-o", "/tmp/fiddle", "main.cpp"},
			envp:     []string{"PATH=/usr/bin"},
			expected: false,
		},
		{
			name:     "Legitimate shell command",
			binary:   "/bin/sh",
			args:     []string{"/bin/sh", "-c", "clang -o /tmp/fiddle main.cpp"},
			envp:     []string{"PATH=/usr/bin"},
			expected: true,
		},
		{
			name:     "Blocked: Shell command with dangerous env",
			binary:   "/bin/sh",
			args:     []string{"/bin/sh", "-c", "clang -o /tmp/fiddle main.cpp"},
			envp:     []string{"LD_PRELOAD=/tmp/malicious.so"},
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			actual := isAllowedExec(tc.binary, "fiddle", tc.args, tc.envp, true)
			if actual != tc.expected {
				t.Errorf("Expected %v, got %v", tc.expected, actual)
			}
		})
	}
}

func TestMatchesPrefixes(t *testing.T) {
	testCases := []struct {
		name     string
		rawPath  string
		expected bool
	}{
		{
			name:     "Allowed /proc/self/maps",
			rawPath:  "/proc/self/maps",
			expected: true,
		},
		{
			name:     "Allowed /proc/self/comm",
			rawPath:  "/proc/self/comm",
			expected: true,
		},
		{
			name:     "Allowed /proc/self/task/<tid>/maps",
			rawPath:  "/proc/self/task/123/maps",
			expected: true,
		},
		{
			name:     "Allowed /proc/self/task/<tid>/comm",
			rawPath:  "/proc/self/task/123/comm",
			expected: true,
		},
		{
			name:     "Allowed /proc/self/task/<tid>/stat",
			rawPath:  "/proc/self/task/123/stat",
			expected: true,
		},
		{
			name:     "Blocked /proc/self/root/etc/passwd",
			rawPath:  "/proc/self/root/etc/passwd",
			expected: false,
		},
		{
			name:     "Blocked /proc/self/task/<tid>/root/etc/passwd",
			rawPath:  "/proc/self/task/123/root/etc/passwd",
			expected: false,
		},
		{
			name:     "Blocked /proc/self/task/<tid>/../<tid>/root/etc/passwd",
			rawPath:  "/proc/self/task/123/../456/root/etc/passwd",
			expected: false,
		},
		{
			name:     "Blocked /proc/self/task/<tid>/maps/../../root/etc/passwd",
			rawPath:  "/proc/self/task/123/maps/../../root/etc/passwd",
			expected: false,
		},
		{
			name:     "Blocked /usr/bin/X11/../../etc/passwd",
			rawPath:  "/usr/bin/X11/../../etc/passwd",
			expected: false,
		},
		{
			name:     "Blocked /proc/thread-self/cwd/shadow",
			rawPath:  "/proc/thread-self/cwd/shadow",
			expected: false,
		},
		{
			name:     "Blocked /dev/stdin (symlink into /proc/self/fd/0)",
			rawPath:  "/dev/stdin",
			expected: false,
		},
		{
			name:     "Blocked /proc/self/statm (prefix boundary of /proc/self/stat)",
			rawPath:  "/proc/self/statm",
			expected: false,
		},
		{
			name:     "Allowed /tmp directory itself",
			rawPath:  "/tmp",
			expected: true,
		},
		{
			name:     "Allowed /tmp/test.txt",
			rawPath:  "/tmp/test.txt",
			expected: true,
		},
		{
			name:     "Blocked /tmp_other (prefix boundary of /tmp/)",
			rawPath:  "/tmp_other",
			expected: false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			normalized, actual := matchesPrefixes(tc.rawPath, readonlyAllowedPrefixes)
			if actual != tc.expected {
				t.Errorf("matchesPrefixes(%q) = (%q, %v), want %v", tc.rawPath, normalized, actual, tc.expected)
			}
		})
	}
}

func TestIsWriteOpenFlags(t *testing.T) {
	testCases := []struct {
		name     string
		flags    uint64
		expected bool
	}{
		{
			name:     "O_RDONLY",
			flags:    unix.O_RDONLY,
			expected: false,
		},
		{
			name:     "O_RDONLY | O_CLOEXEC | O_DIRECTORY",
			flags:    unix.O_RDONLY | unix.O_CLOEXEC | unix.O_DIRECTORY,
			expected: false,
		},
		{
			name:     "O_WRONLY",
			flags:    unix.O_WRONLY,
			expected: true,
		},
		{
			name:     "O_RDWR",
			flags:    unix.O_RDWR,
			expected: true,
		},
		{
			name:     "O_RDONLY | O_TRUNC",
			flags:    unix.O_RDONLY | unix.O_TRUNC,
			expected: true,
		},
		{
			name:     "O_RDONLY | O_CREAT",
			flags:    unix.O_RDONLY | unix.O_CREAT,
			expected: true,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if actual := isWriteOpenFlags(tc.flags); actual != tc.expected {
				t.Errorf("isWriteOpenFlags(0x%x) = %v, want %v", tc.flags, actual, tc.expected)
			}
		})
	}
}

func TestIsAncestorOfPrefix(t *testing.T) {
	testCases := []struct {
		name       string
		normalized string
		expected   bool
	}{
		{
			name:       "Ancestor /usr of /usr/lib/",
			normalized: "/usr",
			expected:   true,
		},
		{
			name:       "Ancestor /home/skia of /home/skia/.cache/fontconfig/",
			normalized: "/home/skia",
			expected:   true,
		},
		{
			name:       "Disallowed /etc/hostname is not an ancestor",
			normalized: "/etc/hostname",
			expected:   false,
		},
		{
			name:       "Disallowed /proc/self/root is not an ancestor",
			normalized: "/proc/self/root",
			expected:   false,
		},
		{
			name:       "Disallowed /proc/self/cwd is not an ancestor",
			normalized: "/proc/self/cwd",
			expected:   false,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			if actual := isAncestorOfPrefix(tc.normalized, readonlyAllowedPrefixes); actual != tc.expected {
				t.Errorf("isAncestorOfPrefix(%q) = %v, want %v", tc.normalized, actual, tc.expected)
			}
		})
	}
}
