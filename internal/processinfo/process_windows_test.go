//go:build windows

package processinfo

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestWindowsProcessLookupAndEnv(t *testing.T) {
	const key = "AHT_PROCESSINFO_TEST_KEY"
	const value = "windows-peb-check"
	t.Setenv(key, value)

	pid := os.Getpid()
	proc, found, err := Lookup(t.Context(), pid)
	if err != nil {
		t.Fatalf("Lookup(%d) error: %v", pid, err)
	}

	if !found {
		t.Fatalf("Lookup(%d) did not find current process", pid)
	}

	if proc.PID != pid || proc.StartIdentity == "" || proc.Executable == "" {
		t.Fatalf("incomplete process info: %+v", proc)
	}

	cwd, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}

	if !strings.EqualFold(filepath.Clean(proc.CWD), filepath.Clean(cwd)) {
		t.Fatalf("CWD mismatch: got %q, want %q", proc.CWD, cwd)
	}

	if len(proc.Args) == 0 {
		t.Fatalf("expected non-empty Args from PEB")
	}

	procs, err := ListWithEnv(t.Context(), []string{key}, func(p Process) bool {
		return p.PID == pid
	})
	if err != nil {
		t.Fatalf("ListWithEnv error: %v", err)
	}

	foundEnv := false
	for _, p := range procs {
		if p.PID == pid && p.Env[key] == value {
			foundEnv = true
			break
		}
	}

	if !foundEnv {
		t.Fatalf("ListWithEnv did not read %s=%s from PEB for pid %d", key, value, pid)
	}
}
