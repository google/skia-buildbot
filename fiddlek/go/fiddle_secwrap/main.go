// Copyright 2026 Google LLC
//
// Use of this source code is governed by a BSD-style license that can be
// found in the LICENSE file.

//go:build unix

// fiddle_secwrap is a wrapper through which fiddles and their builds are
// executed. It blocks certain syscalls and traces others, ensuring that
// user-supplied code cannot access certain parts of the system.
package main

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"unsafe"

	"github.com/google/shlex"
	"go.skia.org/infra/go/skerr"
	"golang.org/x/sys/unix"
)

// Lock the main goroutine to the initial OS thread (TID == PID) during init()
// before the Go runtime unlocks it prior to calling main(), ensuring
// PTRACE_TRACEME in doChild() runs on the thread PID expected by doTrace().
func init() {
	if len(os.Args) > 1 && os.Args[1] == "--child" {
		runtime.LockOSThread()
	}
}

func slicePtrFromStrings(strs []string) ([]*byte, error) {
	ptrs := make([]*byte, len(strs)+1)
	for i, s := range strs {
		p, err := unix.BytePtrFromString(s)
		if err != nil {
			return nil, err
		}
		ptrs[i] = p
	}
	return ptrs, nil
}

func doChild(args []string) error {
	runtime.LockOSThread()

	filter := buildSeccompFilter()
	prog := &unix.SockFprog{
		Len:    uint16(len(filter)),
		Filter: &filter[0],
	}
	argv0p, err := unix.BytePtrFromString(args[0])
	if err != nil {
		return skerr.Wrap(err)
	}
	argvp, err := slicePtrFromStrings(args)
	if err != nil {
		return skerr.Wrap(err)
	}
	envvp, err := slicePtrFromStrings(os.Environ())
	if err != nil {
		return skerr.Wrap(err)
	}
	rLimitCPU := unix.Rlimit{Cur: 20, Max: 20}
	rLimitAS := unix.Rlimit{Cur: 2000000000, Max: 2000000000}
	pid := uintptr(unix.Getpid())

	// Perform the entire ptrace/seccomp/execve sequence using RawSyscall so the
	// Go scheduler (entersyscall/exitsyscall) and garbage collector never run
	// after PTRACE_TRACEME or after the seccomp filter is installed.
	if _, _, errno := unix.RawSyscall(unix.SYS_PTRACE, unix.PTRACE_TRACEME, 0, 0); errno != 0 {
		return skerr.Wrapf(errno, "ptrace TRACEME")
	}
	if _, _, errno := unix.RawSyscall(unix.SYS_KILL, pid, uintptr(unix.SIGSTOP), 0); errno != 0 {
		return skerr.Wrap(errno)
	}
	_, _, _ = unix.RawSyscall(unix.SYS_SETRLIMIT, unix.RLIMIT_CPU, uintptr(unsafe.Pointer(&rLimitCPU)), 0)
	_, _, _ = unix.RawSyscall(unix.SYS_SETRLIMIT, unix.RLIMIT_AS, uintptr(unsafe.Pointer(&rLimitAS)), 0)
	if _, _, errno := unix.RawSyscall6(unix.SYS_PRCTL, unix.PR_SET_NO_NEW_PRIVS, 1, 0, 0, 0, 0); errno != 0 {
		return skerr.Wrapf(errno, "prctl(NO_NEW_PRIVS)")
	}
	if _, _, errno := unix.RawSyscall6(unix.SYS_PRCTL, unix.PR_SET_SECCOMP, unix.SECCOMP_MODE_FILTER, uintptr(unsafe.Pointer(prog)), 0, 0, 0); errno != 0 {
		return skerr.Wrapf(errno, "prctl(SECCOMP)")
	}
	if _, _, errno := unix.RawSyscall(unix.SYS_EXECVE, uintptr(unsafe.Pointer(argv0p)), uintptr(unsafe.Pointer(&argvp[0])), uintptr(unsafe.Pointer(&envvp[0]))); errno != 0 {
		_, _, _ = unix.RawSyscall(unix.SYS_KILL, pid, uintptr(unix.SIGKILL), 0)
		return skerr.Wrapf(errno, "Couldn't run child")
	}
	runtime.KeepAlive(filter)
	runtime.KeepAlive(prog)
	runtime.KeepAlive(argv0p)
	runtime.KeepAlive(argvp)
	runtime.KeepAlive(envvp)
	return nil
}

// Flags.
var (
	buildMode bool
)

var execveAllowedBinaries = []string{
	"/usr/bin/ar",
	"/usr/bin/clang",
	"/usr/bin/clang++",
	"/usr/bin/ld",
	"/usr/bin/ninja",
	"/usr/bin/nm",
	"/usr/lib/llvm-19/bin/clang",
	// The below is run by ninja, so it needs to be included here. If you add
	// any more shells, be sure to keep them in sync with isShellCommand.
	"/bin/sh",
}

func isShellCommand(name string) bool {
	return name == "/bin/sh" || name == "sh"
}

var (
	mkdirAllowedPrefixes    = []string{"/tmp/", "/var/cache/fontconfig/", "/home/skia/.cache/fontconfig/"}
	unlinkAllowedPrefixes   = []string{"/tmp/", "/home/skia/.cache/fontconfig/"}
	writingAllowedPrefixes  = []string{"/tmp/", "/var/cache/fontconfig/", "/home/skia/.cache/fontconfig/", "/dev/null"}
	linkAllowedPrefixes     = []string{"/tmp/"}
	mknodAllowedPrefixes    = []string{"/tmp/"}
	renameAllowedPrefixes   = []string{"/tmp/"}
	readonlyAllowedPrefixes = []string{
		"/dev/null",
		"/dev/urandom",
		"/etc/arch-release",
		"/etc/debian_version",
		"/etc/env.d/",
		"/etc/fiddle/",
		"/etc/fonts/",
		"/etc/gentoo-release",
		"/etc/glvnd/",
		"/etc/ld.so.cache",
		"/etc/ld.so.conf.d/",
		"/etc/ld.so.conf",
		"/etc/lsb-release",
		"/etc/os-release",
		"/etc/redhat-release",
		"/home/skia/.cache/fontconfig/",
		"/lib/",
		"/mnt/pd0/",
		"/proc/self/cgroup",
		"/proc/self/cmdline",
		"/proc/self/comm",
		"/proc/self/exe",
		"/proc/self/maps",
		"/proc/self/mountinfo",
		"/proc/self/stat",
		"/proc/self/status",
		"/sys/fs/",
		"/sys/devices/system/cpu/",
		"/tmp/",
		"/usr/etc/",
		"/usr/lib/",
		"/usr/lib32/",
		"/usr/local/lib/",
		"/usr/local/share/fonts/",
		"/usr/share/",
		"/var/cache/fontconfig/",
		"skia.conf",
	}
)

var allowedCmdRegex = regexp.MustCompile(`^[a-zA-Z0-9\s\-\.\/_=\+:,*\?\@\"'\$]+$`)

func isAllowedExec(name string, allowedExec string, args, envp []string, buildMode bool) bool {
	if name == allowedExec {
		return true
	}
	if !buildMode {
		fmt.Fprintf(os.Stderr, "not in build mode but exec is %s\n", name)
		return false
	}
	isAllowedBinary := false
	for _, allowed := range execveAllowedBinaries {
		if allowed == name || filepath.Base(allowed) == name {
			isAllowedBinary = true
			break
		}
	}
	if !isAllowedBinary {
		fmt.Fprintf(os.Stderr, "%s is not in %v\n", name, execveAllowedBinaries)
		return false
	}
	if isShellCommand(name) {
		if len(args) != 3 || args[1] != "-c" {
			fmt.Fprintf(os.Stderr, "invalid shell command: %v\n", args)
			return false
		}
		cmd := args[2]
		cmdArgs, err := shlex.Split(cmd)
		if err != nil {
			fmt.Fprintf(os.Stderr, "failed parsing command: %s\n", err)
			return false
		}
		if len(cmdArgs) == 0 {
			fmt.Fprintf(os.Stderr, "no args for shell command: %v\n", args)
			return false
		}
		name := cmdArgs[0]

		// Disallow nested shells.
		if isShellCommand(name) {
			fmt.Fprintf(os.Stderr, "disallowing nested shell command: %v\n", args)
			return false
		}
		return isAllowedExec(name, allowedExec, cmdArgs, envp, buildMode)
	}

	// Prevent shell injection, redirection, piping, command substitution, etc.
	fullCmd := strings.Join(args, " ")
	if !allowedCmdRegex.MatchString(fullCmd) {
		fmt.Fprintf(os.Stderr, "invalid characters in command: %s\n", fullCmd)
		return false
	}

	// Inspect for dangerous compiler flags that could allow arbitrary code
	// execution.
	if strings.Contains(fullCmd, "-fplugin=") ||
		strings.Contains(fullCmd, "-Xclang") ||
		strings.Contains(fullCmd, "-load") ||
		strings.Contains(fullCmd, "-specs=") {
		fmt.Fprintf(os.Stderr, "command contains illegal flags: %s\n", fullCmd)
		return false
	}

	// Prevent attackers from using LD_PRELOAD, LD_LIBRARY_PATH, or other
	// dangerous variables to hijack the process.
	for _, env := range envp {
		if strings.HasPrefix(env, "LD_") ||
			strings.HasPrefix(env, "DYLD_") ||
			strings.HasPrefix(env, "PYTHON") ||
			strings.HasPrefix(env, "PERL") ||
			strings.HasPrefix(env, "RUBY") ||
			strings.HasPrefix(env, "NODE_") ||
			strings.HasPrefix(env, "BASH_FUNC_") ||
			strings.Contains(env, "IFS=") {
			fmt.Fprintf(os.Stderr, "command has illegal environment variable: %s\n", env)
			return false
		}
	}

	return true
}

var procSelfTaskRegex = regexp.MustCompile(`^/proc/self/task/[0-9]+/`)

func matchesPrefixes(rawPath string, prefixes []string) (string, bool) {
	const maxSymlinks = 40
	symlinks := 0
	current := "/"
	parts := strings.Split(rawPath, "/")
	for len(parts) > 0 {
		part := parts[0]
		parts = parts[1:]
		if part == "" || part == "." {
			continue
		}
		if part == ".." {
			if current == "/proc" || strings.HasPrefix(current, "/proc/") {
				return "", false
			}
			current = filepath.Dir(current)
			continue
		}
		next := filepath.Join(current, part)
		if next != "/proc" && !strings.HasPrefix(next, "/proc/") {
			if fi, err := os.Lstat(next); err == nil && fi.Mode()&os.ModeSymlink != 0 {
				symlinks++
				if symlinks > maxSymlinks {
					return "", false
				}
				target, err := os.Readlink(next)
				if err != nil {
					return "", false
				}
				if strings.HasPrefix(target, "/") {
					current = "/"
				}
				parts = append(strings.Split(target, "/"), parts...)
				continue
			}
		}
		current = next
	}
	normalized := procSelfTaskRegex.ReplaceAllString(current, "/proc/self/")
	for _, prefix := range prefixes {
		if strings.HasSuffix(prefix, "/") {
			if strings.HasPrefix(normalized, prefix) || normalized+"/" == prefix {
				return normalized, true
			}
		} else if normalized == prefix {
			return normalized, true
		}
	}
	return normalized, false
}

var procSelfFdRegex = regexp.MustCompile(`^/proc/self/fd/[0-9]+$`)

// isAncestorOfPrefix returns true if normalized is a parent directory of at
// least one of the given prefixes (e.g. "/usr" for "/usr/bin/"). libc's
// realpath() calls readlink() on each parent component starting from "/".
func isAncestorOfPrefix(normalized string, prefixes []string) bool {
	if normalized == "" {
		return false
	}
	dirPrefix := normalized + "/"
	if normalized == "/" {
		dirPrefix = "/"
	}
	for _, prefix := range prefixes {
		if strings.HasPrefix(prefix, dirPrefix) {
			return true
		}
	}
	return false
}

// testAgainstPrefixes verifies that the given name begins with one of the given
// prefixes. If the name is a relative path, it is resolved against the child's
// current working directory (when dirfd is AT_FDCWD) or the directory referred
// to by dirfd. Exits the process with a non-zero code if the name is invalid.
func testAgainstPrefixes(child int, dirfd int, caller string, name string, prefixes []string) {
	rawPath := name
	if !strings.HasPrefix(name, "/") {
		linkPath := fmt.Sprintf("/proc/%d/cwd", child)
		if int32(dirfd) != unix.AT_FDCWD {
			linkPath = fmt.Sprintf("/proc/%d/fd/%d", child, int32(dirfd))
		}
		baseDir, err := os.Readlink(linkPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "Failed to read base dir (%s) of child %d: %v\n", linkPath, child, err)
			childFail(child, "Failed to read base dir.")
		}
		rawPath = baseDir + "/" + name
	}

	normalized, okay := matchesPrefixes(rawPath, prefixes)
	if !okay && (caller == "readlink" || caller == "readlinkat") {
		okay = isAncestorOfPrefix(normalized, prefixes) || procSelfFdRegex.MatchString(normalized)
	}
	if !okay {
		fmt.Fprintf(os.Stderr, "Invalid filename: %s (normalized: %s)\n", name, normalized)
		fmt.Fprintf(os.Stderr, "%s: %s\n", caller, name)
		childFail(child, "Invalid filename.")
	}
}

// childFail logs an error, kills the subprocess, and exits with code -1.
func childFail(child int, message string) {
	fmt.Fprintf(os.Stderr, "%s\n", message)
	if err := unix.Kill(child, unix.SIGKILL); err != nil {
		fmt.Fprintf(os.Stderr, "failed to kill subprocess: %s\n", err)
	}
	os.Exit(-1)
}

// readString copies a string out of the child's address space.
func readString(pid int, addr uint64) string {
	var buf bytes.Buffer

	// Read one 64-bit register's worth of bytes at a time.
	data := make([]byte, 8)
	readBytes := 0
	const maxReadBytes = 128 * 1024 // 128 KB limit
	for {
		if readBytes >= maxReadBytes {
			childFail(pid, fmt.Sprintf("readString hit maxReadBytes (%d)", maxReadBytes))
		}
		n, err := unix.PtracePeekData(pid, uintptr(addr), data)
		if err != nil || n == 0 {
			break
		}
		idx := bytes.IndexByte(data[:n], 0)
		if idx >= 0 {
			buf.Write(data[:idx])
			break
		}
		buf.Write(data[:n])
		addr += 8
		readBytes += n
	}
	return buf.String()
}

// readStringArray reads a null-terminated array of string pointers from the child's address space.
func readStringArray(pid int, addr uint64) []string {
	var strs []string

	// Read one 64-bit register's worth of bytes at a time.
	ptrData := make([]byte, 8)
	const maxElements = 4096 // Limit array size to prevent infinite loops
	for i := 0; ; i++ {
		if i == maxElements {
			childFail(pid, fmt.Sprintf("readStringArray hit maxElements (%d)", maxElements))
		}
		n, err := unix.PtracePeekData(pid, uintptr(addr), ptrData)
		if err != nil || n != 8 {
			break
		}
		strAddr := binary.LittleEndian.Uint64(ptrData)
		if strAddr == 0 {
			break
		}
		strs = append(strs, readString(pid, strAddr))
		addr += 8
	}
	return strs
}

// readUint64 reads a single uint64 value from the child's address space.
func readUint64(pid int, addr uint64) uint64 {
	data := make([]byte, 8)
	n, err := unix.PtracePeekData(pid, uintptr(addr), data)
	if err != nil || n != 8 {
		childFail(pid, fmt.Sprintf("Failed to read uint64 at 0x%x: %v (n=%d)", addr, err, n))
	}
	return binary.LittleEndian.Uint64(data)
}

func isWriteOpenFlags(flags uint64) bool {
	return (flags&unix.O_ACCMODE) != unix.O_RDONLY || (flags&(unix.O_CREAT|unix.O_TRUNC)) != 0
}

// buildSeccompFilter builds a set of filters used to allow, deny, or trace
// (in order to make the decision based on their properties) syscalls.
// See the following for more detail:
//
// https://outflux.net/teach-seccomp/
// A tutorial on how to use seccomp. This repository formerly had a stripped-
// down copy of seccomp-bpf.h from this tutorial. That has been folded into
// this function.
//
// https://www.kernel.org/doc/Documentation/networking/filter.txt
// Detailed documentation of the features used here, including the BPF
// instruction set.
//
// https://man7.org/linux/man-pages/man2/seccomp.2.html
// Man page for seccomp itself.
//
// https://datatracker.ietf.org/doc/rfc9669/
// A detailed description of the BPF Instruction Set Architecture.
func buildSeccompFilter() []unix.SockFilter {
	// Offset for seccomp_data struct
	const syscallNr = 0
	const archNr = 4

	// BPF instruction helper macros
	stmt := func(code uint16, k uint32) unix.SockFilter {
		return unix.SockFilter{Code: code, K: k}
	}
	jump := func(code uint16, k uint32, jt uint8, jf uint8) unix.SockFilter {
		return unix.SockFilter{Code: code, K: k, Jt: jt, Jf: jf}
	}

	allowSyscall := func(syscallNum uint32) []unix.SockFilter {
		return []unix.SockFilter{
			jump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, syscallNum, 0, 1),
			stmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_ALLOW),
		}
	}

	traceSyscall := func(syscallNum uint32) []unix.SockFilter {
		return []unix.SockFilter{
			jump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, syscallNum, 0, 1),
			stmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_TRACE),
		}
	}

	filter := []unix.SockFilter{
		// VALIDATE_ARCHITECTURE
		stmt(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, archNr),
		jump(unix.BPF_JMP|unix.BPF_JEQ|unix.BPF_K, unix.AUDIT_ARCH_X86_64, 1, 0),
		stmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS),

		// EXAMINE_SYSCALL
		stmt(unix.BPF_LD|unix.BPF_W|unix.BPF_ABS, syscallNr),
	}

	allowedSyscalls := []uint32{
		unix.SYS_ACCESS,
		unix.SYS_ARCH_PRCTL,
		unix.SYS_BRK,
		unix.SYS_CHDIR,
		unix.SYS_CHMOD,
		unix.SYS_CHOWN,
		unix.SYS_CLOCK_GETTIME,
		unix.SYS_CLONE,
		unix.SYS_CLONE3,
		unix.SYS_CLOSE,
		unix.SYS_DUP,
		unix.SYS_DUP2,
		unix.SYS_EXIT_GROUP,
		unix.SYS_EXIT,
		unix.SYS_FACCESSAT,
		unix.SYS_FACCESSAT2,
		unix.SYS_FADVISE64,
		unix.SYS_FCHDIR,
		unix.SYS_FCNTL,
		unix.SYS_FSTAT,
		unix.SYS_FSTATFS,
		unix.SYS_FTRUNCATE,
		unix.SYS_FUTEX,
		unix.SYS_GETCWD,
		unix.SYS_GETDENTS,
		unix.SYS_GETDENTS64,
		unix.SYS_GETEGID,
		unix.SYS_GETEUID,
		unix.SYS_GETGID,
		unix.SYS_GETPGRP,
		unix.SYS_GETPID,
		unix.SYS_GETPPID,
		unix.SYS_GETRANDOM,
		unix.SYS_GETRESGID,
		unix.SYS_GETRESUID,
		unix.SYS_GETRLIMIT,
		unix.SYS_GETRUSAGE,
		unix.SYS_GETTID,
		unix.SYS_GETUID,
		unix.SYS_IOCTL,
		unix.SYS_LSEEK,
		unix.SYS_LSTAT,
		unix.SYS_MADVISE,
		unix.SYS_MMAP,
		unix.SYS_MPROTECT,
		unix.SYS_MREMAP,
		unix.SYS_MUNMAP,
		unix.SYS_NEWFSTATAT,
		unix.SYS_PIPE,
		unix.SYS_PIPE2,
		unix.SYS_PPOLL,
		unix.SYS_PREAD64,
		unix.SYS_PRLIMIT64,
		unix.SYS_PWRITE64,
		unix.SYS_READ,
		unix.SYS_RSEQ,
		unix.SYS_RT_SIGACTION,
		unix.SYS_RT_SIGPENDING,
		unix.SYS_RT_SIGPROCMASK,
		unix.SYS_RT_SIGRETURN,
		unix.SYS_RT_SIGSUSPEND,
		unix.SYS_SCHED_GETAFFINITY,
		unix.SYS_SCHED_YIELD,
		unix.SYS_SET_ROBUST_LIST,
		unix.SYS_SET_TID_ADDRESS,
		unix.SYS_SETPGID,
		unix.SYS_SHMCTL,
		unix.SYS_SIGALTSTACK,
		unix.SYS_STAT,
		unix.SYS_STATFS,
		unix.SYS_STATX,
		unix.SYS_SYSINFO,
		unix.SYS_TGKILL,
		unix.SYS_UMASK,
		unix.SYS_UNAME,
		unix.SYS_VFORK,
		unix.SYS_WAIT4,
		unix.SYS_WAITID,
		unix.SYS_WRITE,
	}
	for _, nr := range allowedSyscalls {
		filter = append(filter, allowSyscall(nr)...)
	}

	tracedSyscalls := []uint32{
		unix.SYS_EXECVE,
		unix.SYS_LINK,
		unix.SYS_LINKAT,
		unix.SYS_MKDIR,
		unix.SYS_MKDIRAT,
		unix.SYS_MKNOD,
		unix.SYS_MKNODAT,
		unix.SYS_OPEN,
		unix.SYS_OPENAT,
		unix.SYS_OPENAT2,
		unix.SYS_READLINK,
		unix.SYS_READLINKAT,
		unix.SYS_RENAME,
		unix.SYS_RENAMEAT,
		unix.SYS_RENAMEAT2,
		unix.SYS_RMDIR,
		unix.SYS_UNLINK,
		unix.SYS_UNLINKAT,
	}
	for _, nr := range tracedSyscalls {
		filter = append(filter, traceSyscall(nr)...)
	}

	// Default to KILL_PROCESS for production.
	filter = append(filter, stmt(unix.BPF_RET|unix.BPF_K, unix.SECCOMP_RET_KILL_PROCESS))

	return filter
}

type waitEvent struct {
	wpid   int
	status unix.WaitStatus
}

// getOtherTasks returns all known ptraced task IDs other than wpid that are not
// currently asleep in the kernel waiting for a vfork child.
func getOtherTasks(wpid int, knownTasks, inVfork map[int]bool) []int {
	var others []int
	for tid := range knownTasks {
		if tid != wpid && !inVfork[tid] {
			others = append(others, tid)
		}
	}
	return others
}

func doTrace(child int, allowedExec string) int {
	var status unix.WaitStatus
	_, err := unix.Wait4(child, &status, 0, nil)
	if err != nil {
		fmt.Fprintf(os.Stderr, "Initial wait4 failed: %v\n", err)
		return -1
	}

	options := unix.PTRACE_O_TRACEEXEC |
		unix.PTRACE_O_TRACESECCOMP |
		unix.PTRACE_O_TRACECLONE |
		unix.PTRACE_O_TRACEFORK |
		unix.PTRACE_O_TRACEVFORK |
		unix.PTRACE_O_TRACEVFORKDONE |
		unix.PTRACE_O_EXITKILL
	err = unix.PtraceSetOptions(child, options)
	if err != nil {
		fmt.Fprintf(os.Stderr, "PtraceSetOptions failed: %v\n", err)
		return -1
	}

	err = unix.PtraceSyscall(child, 0)
	if err != nil {
		fmt.Fprintf(os.Stderr, "PtraceSyscall failed: %v\n", err)
		return -1
	}

	syscallEntry := make(map[int]bool)
	knownTasks := map[int]bool{child: true}
	inVfork := make(map[int]bool)
	var pendingEvents []waitEvent

	for {
		var wpid int
		if len(pendingEvents) > 0 {
			ev := pendingEvents[0]
			pendingEvents = pendingEvents[1:]
			wpid = ev.wpid
			status = ev.status
		} else {
			wpid, err = unix.Wait4(-1, &status, unix.WALL, nil)
			if err != nil {
				if err == unix.ECHILD {
					break
				}
				continue
			}
		}

		if status.Exited() {
			delete(knownTasks, wpid)
			delete(inVfork, wpid)
			delete(syscallEntry, wpid)
			if wpid == child {
				return status.ExitStatus()
			}
			continue
		}

		if status.Signaled() {
			delete(knownTasks, wpid)
			delete(inVfork, wpid)
			delete(syscallEntry, wpid)
			if wpid == child {
				return 1
			}
			continue
		}

		knownTasks[wpid] = true

		if status.Stopped() {
			sig := status.StopSignal()
			if sig == unix.SIGTRAP {
				event := uint32(status) >> 16
				if event == unix.PTRACE_EVENT_CLONE || event == unix.PTRACE_EVENT_FORK || event == unix.PTRACE_EVENT_VFORK {
					if newPid, err := unix.PtraceGetEventMsg(wpid); err == nil {
						knownTasks[int(newPid)] = true
					}
					if event == unix.PTRACE_EVENT_VFORK {
						inVfork[wpid] = true
					}
				} else if event == unix.PTRACE_EVENT_VFORK_DONE {
					delete(inVfork, wpid)
				} else if event == unix.PTRACE_EVENT_SECCOMP {
					// Freeze all other tasks before inspecting user-space memory and keep
					// them frozen until the kernel finishes executing this syscall so a
					// second thread cannot modify syscall arguments (TOCTOU).
					// Only do this when running the untrusted fiddle binary (!buildMode),
					// as buildMode runs trusted ninja/clang subprocesses.
					var otherTids []int
					if !buildMode {
						otherTids = getOtherTasks(wpid, knownTasks, inVfork)
					}
					var pausedTids []int
					if len(otherTids) > 0 {
						alreadyPending := make(map[int]bool, len(pendingEvents))
						for _, ev := range pendingEvents {
							alreadyPending[ev.wpid] = true
						}
						for _, tid := range otherTids {
							if alreadyPending[tid] {
								continue
							}
							var tidStatus unix.WaitStatus
							rpid, werr := unix.Wait4(tid, &tidStatus, unix.WALL|unix.WNOHANG, nil)
							if werr == nil && rpid == tid {
								if tidStatus.Exited() || tidStatus.Signaled() {
									delete(knownTasks, tid)
									delete(inVfork, tid)
									delete(syscallEntry, tid)
								} else if tidStatus.Stopped() {
									pendingEvents = append(pendingEvents, waitEvent{wpid: tid, status: tidStatus})
								}
								continue
							}
							_, _, errno := unix.Syscall(unix.SYS_TKILL, uintptr(tid), uintptr(unix.SIGSTOP), 0)
							if errno == unix.ESRCH {
								delete(knownTasks, tid)
								delete(inVfork, tid)
								delete(syscallEntry, tid)
								continue
							}
							for {
								_, werr := unix.Wait4(tid, &tidStatus, unix.WALL, nil)
								if werr == unix.EINTR {
									continue
								}
								if werr != nil {
									delete(knownTasks, tid)
									delete(inVfork, tid)
									delete(syscallEntry, tid)
								} else if tidStatus.Exited() || tidStatus.Signaled() {
									delete(knownTasks, tid)
									delete(inVfork, tid)
									delete(syscallEntry, tid)
								} else if tidStatus.Stopped() {
									if tidStatus.StopSignal() == unix.SIGSTOP && (uint32(tidStatus)>>16) == 0 {
										pausedTids = append(pausedTids, tid)
									} else {
										pendingEvents = append(pendingEvents, waitEvent{wpid: tid, status: tidStatus})
									}
								}
								break
							}
						}
					}

					var regs unix.PtraceRegs
					if err := unix.PtraceGetRegs(wpid, &regs); err != nil {
						fmt.Fprintf(os.Stderr, "The child %d failed to get regs: %v\n", wpid, err)
						for _, tid := range pausedTids {
							_ = unix.PtraceSyscall(tid, 0)
						}
						continue
					}

					syscallNum := regs.Orig_rax
					// Uncomment for very verbose logging of all traced syscalls.
					// fmt.Fprintf(os.Stderr, "Traced syscall: %d\n", syscallNum)

					switch syscallNum {
					case unix.SYS_EXECVE:
						name := readString(wpid, regs.Rdi)
						args := readStringArray(wpid, regs.Rsi)
						envp := readStringArray(wpid, regs.Rdx)
						if !isAllowedExec(name, allowedExec, args, envp, buildMode) {
							fmt.Fprintf(os.Stderr, "Invalid exec: %v\n", args)
							childFail(wpid, "Invalid exec.")
						}
					case unix.SYS_OPEN:
						name := readString(wpid, regs.Rdi)
						flags := regs.Rsi
						prefixes := readonlyAllowedPrefixes
						if isWriteOpenFlags(flags) {
							prefixes = writingAllowedPrefixes
						}
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "open", name, prefixes)
					case unix.SYS_OPENAT:
						dirfd := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						flags := regs.Rdx
						prefixes := readonlyAllowedPrefixes
						if isWriteOpenFlags(flags) {
							prefixes = writingAllowedPrefixes
						}
						testAgainstPrefixes(wpid, dirfd, "openat", name, prefixes)
					case unix.SYS_OPENAT2:
						dirfd := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						flags := readUint64(wpid, regs.Rdx)
						prefixes := readonlyAllowedPrefixes
						if isWriteOpenFlags(flags) {
							prefixes = writingAllowedPrefixes
						}
						testAgainstPrefixes(wpid, dirfd, "openat2", name, prefixes)
					case unix.SYS_MKDIR:
						name := readString(wpid, regs.Rdi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "mkdir", name, mkdirAllowedPrefixes)
					case unix.SYS_MKDIRAT:
						dirfd := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, dirfd, "mkdirat", name, mkdirAllowedPrefixes)
					case unix.SYS_RMDIR:
						name := readString(wpid, regs.Rdi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "rmdir", name, mkdirAllowedPrefixes)
					case unix.SYS_UNLINK:
						name := readString(wpid, regs.Rdi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "unlink", name, unlinkAllowedPrefixes)
					case unix.SYS_UNLINKAT:
						dirfd := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, dirfd, "unlinkat", name, unlinkAllowedPrefixes)
					case unix.SYS_MKNOD:
						name := readString(wpid, regs.Rdi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "mknod", name, mknodAllowedPrefixes)
					case unix.SYS_MKNODAT:
						dirfd := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, dirfd, "mknodat", name, mknodAllowedPrefixes)
					case unix.SYS_LINK:
						name := readString(wpid, regs.Rdi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "link", name, linkAllowedPrefixes)
						name2 := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "link", name2, linkAllowedPrefixes)
					case unix.SYS_LINKAT:
						dirfd1 := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, dirfd1, "linkat", name, linkAllowedPrefixes)
						dirfd2 := int(int32(regs.Rdx))
						name2 := readString(wpid, regs.R10)
						testAgainstPrefixes(wpid, dirfd2, "linkat", name2, linkAllowedPrefixes)
					case unix.SYS_RENAME:
						name := readString(wpid, regs.Rdi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "rename", name, renameAllowedPrefixes)
						name2 := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "rename", name2, renameAllowedPrefixes)
					case unix.SYS_RENAMEAT, unix.SYS_RENAMEAT2:
						dirfd1 := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, dirfd1, "renameat*", name, renameAllowedPrefixes)
						dirfd2 := int(int32(regs.Rdx))
						name2 := readString(wpid, regs.R10)
						testAgainstPrefixes(wpid, dirfd2, "renameat*", name2, renameAllowedPrefixes)
					case unix.SYS_READLINK:
						name := readString(wpid, regs.Rdi)
						testAgainstPrefixes(wpid, unix.AT_FDCWD, "readlink", name, readonlyAllowedPrefixes)
					case unix.SYS_READLINKAT:
						dirfd := int(int32(regs.Rdi))
						name := readString(wpid, regs.Rsi)
						testAgainstPrefixes(wpid, dirfd, "readlinkat", name, readonlyAllowedPrefixes)
					default:
						// childFail will kill the process
						childFail(wpid, fmt.Sprintf("Untracked system call: %d", syscallNum))
					}

					if len(otherTids) > 0 {
						if err := unix.PtraceSyscall(wpid, 0); err == nil {
							for {
								var wpidStatus unix.WaitStatus
								_, werr := unix.Wait4(wpid, &wpidStatus, unix.WALL, nil)
								if werr == unix.EINTR {
									continue
								}
								if werr != nil {
									break
								}
								status = wpidStatus
								if status.Exited() || status.Signaled() {
									break
								}
								if status.Stopped() {
									if status.StopSignal() == unix.SIGTRAP && (uint32(status)>>16) == unix.PTRACE_EVENT_EXEC {
										_ = unix.PtraceSyscall(wpid, 0)
										continue
									}
									break
								}
							}
						}
						for _, tid := range pausedTids {
							_ = unix.PtraceSyscall(tid, 0)
						}
						if status.Exited() {
							delete(knownTasks, wpid)
							delete(inVfork, wpid)
							delete(syscallEntry, wpid)
							if wpid == child {
								return status.ExitStatus()
							}
							continue
						}
						if status.Signaled() {
							delete(knownTasks, wpid)
							delete(inVfork, wpid)
							delete(syscallEntry, wpid)
							if wpid == child {
								return 1
							}
							continue
						}
					}
				} else if event == 0 {
					// Traditional ptrace syscall trap
					var regs unix.PtraceRegs
					if err := unix.PtraceGetRegs(wpid, &regs); err == nil {
						if !syscallEntry[wpid] {
							syscallEntry[wpid] = true
						} else {
							syscallEntry[wpid] = false
						}
					}
				}
			}
		}

		// If the child process received a signal other than SIGTRAP or SIGSTOP
		// (which ptrace itself uses to pause the process), forward that signal
		// to the child process.
		var signal int
		if status.Stopped() && status.StopSignal() != unix.SIGTRAP && status.StopSignal() != unix.SIGSTOP {
			signal = int(status.StopSignal())
		}
		if err := unix.PtraceSyscall(wpid, signal); err != nil && err != unix.ESRCH {
			fmt.Fprintf(os.Stderr, "failed ptrace: %s\n", err)
		}
	}
	return 0
}

func main() {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()

	if len(os.Args) > 1 && os.Args[1] == "--child" {
		if err := doChild(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "%s\n", err)
			os.Exit(-1)
		}
		return
	}

	if len(os.Args) < 2 {
		fmt.Fprintf(os.Stderr, "Usage: secwrap [--build] <allowed_exec> [checkout_path] <args...>\n")
		os.Exit(-1)
	}

	args := os.Args[1:]
	if args[0] == "--build" {
		buildMode = true
		args = args[1:]
	}

	if len(args) < 1 {
		fmt.Fprintf(os.Stderr, "Usage: secwrap [--build] <allowed_exec> [checkout_path] <args...>\n")
		os.Exit(-1)
	}

	allowedExec := args[0]
	args = args[1:]

	var checkout string
	if len(args) > 0 && strings.HasPrefix(args[0], "/") {
		checkout = args[0]
		if !strings.HasSuffix(checkout, "/") {
			checkout += "/"
		}
		writingAllowedPrefixes = append(writingAllowedPrefixes, checkout)
		linkAllowedPrefixes = append(linkAllowedPrefixes, checkout)
		unlinkAllowedPrefixes = append(unlinkAllowedPrefixes, checkout)
		renameAllowedPrefixes = append(renameAllowedPrefixes, checkout)
		readonlyAllowedPrefixes = append(readonlyAllowedPrefixes, checkout)
		args = args[1:]
	}

	writingAllowedPrefixes = append(writingAllowedPrefixes, "/dev/null")
	readonlyAllowedPrefixes = append(
		readonlyAllowedPrefixes,
		"/dev/null",
		"/dev/urandom",
		"/usr/bin/",
		"/usr/include/",
		"/usr/local/include/",
		"/bin/",
		"/lib64/",
		"/usr/lib64/",
	)

	cmd := exec.Command(os.Args[0], append([]string{"--child"}, args...)...)
	cmd.Stdin = os.Stdin
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr

	if err := cmd.Start(); err != nil {
		fmt.Fprintf(os.Stderr, "Failed to start child: %v\n", err)
		os.Exit(-1)
	}

	exitCode := doTrace(cmd.Process.Pid, allowedExec)
	os.Exit(exitCode)
}
