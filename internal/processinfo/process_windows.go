//go:build windows

package processinfo

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"unicode/utf16"
	"unsafe"

	"golang.org/x/sys/windows"
)

const (
	processBasicInfoClass = 0

	pebProcessParametersOffset  = 0x20
	paramsCurrentDirOffset      = 0x38
	paramsCommandLineOffset     = 0x70
	paramsEnvironmentOffset     = 0x80
	paramsEnvironmentSizeOffset = 0x3F0

	maxReadStringBytes = 128 << 10
	maxReadEnvBytes    = 2 << 20
	envChunkBytes      = 32 << 10
)

var (
	ntdll                           = windows.NewLazySystemDLL("ntdll.dll")
	procNtQueryInformationProcess   = ntdll.NewProc("NtQueryInformationProcess")
	selfUserSIDMu                   sync.Mutex
	selfUserSID                     *windows.SID
	errUnsupportedProcessParameters = errors.New("unsupported process parameters layout")
)

type processBasicInformation struct {
	Reserved1       uintptr
	PebBaseAddress  uintptr
	Reserved2       [2]uintptr
	UniqueProcessID uintptr
	Reserved3       uintptr
}

type unicodeString64 struct {
	Length        uint16
	MaximumLength uint16
	_             uint32
	Buffer        uintptr
}

// List returns a best-effort snapshot of processes owned by the current user.
func List(ctx context.Context) ([]Process, error) {
	return ListWithEnv(ctx, nil, nil)
}

// ListWithEnv is List that also records the values of envKeys in Process.Env.
func ListWithEnv(
	ctx context.Context,
	envKeys []string,
	includeEnv func(Process) bool,
) ([]Process, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("process listing context: %w", err)
	}

	selfSID, err := currentUserSID()
	if err != nil {
		return nil, err
	}

	entries, err := snapshotProcesses()
	if err != nil {
		return nil, err
	}

	processes := make([]Process, 0, len(entries))
	for _, entry := range entries {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("process listing context: %w", err)
		}

		proc, ok := inspectWindowsProcess(entry, selfSID, envKeys, includeEnv)
		if !ok {
			continue
		}

		processes = append(processes, proc)
	}

	return processes, nil
}

// Lookup returns the current-user process identified by pid.
func Lookup(ctx context.Context, pid int) (Process, bool, error) {
	var zero Process
	if err := ctx.Err(); err != nil {
		return zero, false, fmt.Errorf("finding process context: %w", err)
	}

	if pid <= 0 {
		return zero, false, nil
	}

	selfSID, err := currentUserSID()
	if err != nil {
		return zero, false, err
	}

	entries, err := snapshotProcesses()
	if err != nil {
		return zero, false, err
	}

	for _, entry := range entries {
		if int(entry.ProcessID) != pid {
			continue
		}

		proc, ok := inspectWindowsProcess(entry, selfSID, nil, nil)
		if !ok {
			return zero, false, nil
		}

		return proc, true, nil
	}

	return zero, false, nil
}

// StartIdentity returns a unique creation-time identity for pid.
func StartIdentity(ctx context.Context, pid int) string {
	proc, found, err := Lookup(ctx, pid)
	if err != nil || !found {
		return ""
	}

	return proc.StartIdentity
}

// CommandName returns the executable filename for pid.
func CommandName(ctx context.Context, pid int) (string, error) {
	if pid <= 0 {
		return "", nil
	}

	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("checking context: %w", err)
	}

	entries, err := snapshotProcesses()
	if err != nil {
		return "", err
	}

	for _, entry := range entries {
		if int(entry.ProcessID) == pid {
			return windows.UTF16ToString(entry.ExeFile[:]), nil
		}
	}

	return "", nil
}

func currentUserSID() (*windows.SID, error) {
	selfUserSIDMu.Lock()
	defer selfUserSIDMu.Unlock()

	if selfUserSID != nil {
		return selfUserSID, nil
	}

	var token windows.Token
	if err := windows.OpenProcessToken(
		windows.CurrentProcess(),
		windows.TOKEN_QUERY,
		&token,
	); err != nil {
		return nil, fmt.Errorf("open current process token: %w", err)
	}
	defer func() { _ = token.Close() }()

	user, err := token.GetTokenUser()
	if err != nil {
		return nil, fmt.Errorf("query current process user: %w", err)
	}

	copied, err := user.User.Sid.Copy()
	if err != nil {
		return nil, fmt.Errorf("copy current process user SID: %w", err)
	}

	selfUserSID = copied
	return selfUserSID, nil
}

func snapshotProcesses() ([]windows.ProcessEntry32, error) {
	snapshot, err := windows.CreateToolhelp32Snapshot(windows.TH32CS_SNAPPROCESS, 0)
	if err != nil {
		return nil, classifyWindowsError("CreateToolhelp32Snapshot", err)
	}
	defer func() { _ = windows.CloseHandle(snapshot) }()

	var entry windows.ProcessEntry32
	entry.Size = uint32(unsafe.Sizeof(entry))

	if err := windows.Process32First(snapshot, &entry); err != nil {
		return nil, classifyWindowsError("Process32First", err)
	}

	entries := make([]windows.ProcessEntry32, 0, 128)
	for {
		entries = append(entries, entry)

		err := windows.Process32Next(snapshot, &entry)
		if err != nil {
			if errors.Is(err, windows.ERROR_NO_MORE_FILES) {
				break
			}

			return nil, classifyWindowsError("Process32Next", err)
		}
	}

	return entries, nil
}

func inspectWindowsProcess(
	entry windows.ProcessEntry32,
	selfSID *windows.SID,
	envKeys []string,
	includeEnv func(Process) bool,
) (Process, bool) {
	pid := entry.ProcessID
	if pid == 0 {
		return Process{}, false
	}

	hasVMRead := true
	handle, err := windows.OpenProcess(
		windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ,
		false,
		pid,
	)
	if err != nil {
		hasVMRead = false
		handle, err = windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, pid)
		if err != nil {
			return Process{}, false
		}
	}
	defer func() { _ = windows.CloseHandle(handle) }()

	remote := remoteProcess{handle: handle}
	if !remote.sameTokenUser(selfSID) {
		return Process{}, false
	}

	var creation, exit, kernel, user windows.Filetime
	if err := windows.GetProcessTimes(handle, &creation, &exit, &kernel, &user); err != nil {
		return Process{}, false
	}

	ticks := uint64(creation.HighDateTime)<<32 | uint64(creation.LowDateTime)
	name := windows.UTF16ToString(entry.ExeFile[:])
	exe := remote.queryExecutable()
	if exe == "" {
		exe = name
	}

	proc := Process{
		PID:           int(pid),
		Name:          name,
		PPID:          int(entry.ParentProcessID),
		StartIdentity: strconv.FormatUint(ticks, 10),
		Executable:    exe,
	}

	if hasVMRead {
		if paramsAddr, ok := remote.readProcessParametersAddress(); ok {
			if cmdLine, err := remote.readUnicodeString(
				paramsAddr + paramsCommandLineOffset,
			); err == nil &&
				cmdLine != "" {
				proc.Args = splitWindowsCommandLine(cmdLine)
			}

			if cwd, err := remote.readUnicodeString(
				paramsAddr + paramsCurrentDirOffset,
			); err == nil {
				proc.CWD = cleanWindowsCWD(cwd)
			}

			if len(envKeys) > 0 && (includeEnv == nil || includeEnv(proc)) {
				if env, err := remote.readProcessEnvironment(
					paramsAddr,
					envKeys,
				); err == nil &&
					len(env) > 0 {
					proc.Env = env
				}
			}
		}
	}

	return proc, true
}

type remoteProcess struct {
	handle windows.Handle
}

func (p remoteProcess) sameTokenUser(selfSID *windows.SID) bool {
	var token windows.Token
	if err := windows.OpenProcessToken(p.handle, windows.TOKEN_QUERY, &token); err != nil {
		return false
	}
	defer func() { _ = token.Close() }()

	user, err := token.GetTokenUser()
	if err != nil || user == nil || user.User.Sid == nil {
		return false
	}

	return selfSID.Equals(user.User.Sid)
}

func (p remoteProcess) queryExecutable() string {
	buf := make([]uint16, windows.MAX_PATH)
	for {
		size := uint32(len(buf))
		err := windows.QueryFullProcessImageName(p.handle, 0, &buf[0], &size)
		if err == nil {
			return windows.UTF16ToString(buf[:size])
		}

		if errors.Is(err, windows.ERROR_INSUFFICIENT_BUFFER) && len(buf) < 32768 {
			buf = make([]uint16, len(buf)*2)
			continue
		}

		return ""
	}
}

func (p remoteProcess) readProcessParametersAddress() (uintptr, bool) {
	// Skip 32-bit WoW64 processes because their PEB uses 32-bit offsets.
	var wow64 bool
	if err := windows.IsWow64Process(p.handle, &wow64); err == nil && wow64 {
		return 0, false
	}

	var pbi processBasicInformation
	var retLen uint32
	status, _, _ := procNtQueryInformationProcess.Call(
		uintptr(p.handle),
		processBasicInfoClass,
		uintptr(unsafe.Pointer(&pbi)),
		unsafe.Sizeof(pbi),
		uintptr(unsafe.Pointer(&retLen)),
	)
	if status != 0 || pbi.PebBaseAddress == 0 {
		return 0, false
	}

	paramsAddr, err := p.readUintptr(pbi.PebBaseAddress + pebProcessParametersOffset)
	if err != nil || paramsAddr == 0 {
		return 0, false
	}

	return paramsAddr, true
}

func (p remoteProcess) readUintptr(address uintptr) (uintptr, error) {
	var value uintptr
	var read uintptr
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&value)), unsafe.Sizeof(value))
	if err := windows.ReadProcessMemory(
		p.handle,
		address,
		&buf[0],
		uintptr(len(buf)),
		&read,
	); err != nil {
		return 0, err
	}

	if read != unsafe.Sizeof(value) {
		return 0, errUnsupportedProcessParameters
	}

	return value, nil
}

func (p remoteProcess) readUnicodeString(address uintptr) (string, error) {
	var str unicodeString64
	var read uintptr
	buf := unsafe.Slice((*byte)(unsafe.Pointer(&str)), unsafe.Sizeof(str))
	if err := windows.ReadProcessMemory(
		p.handle,
		address,
		&buf[0],
		uintptr(len(buf)),
		&read,
	); err != nil {
		return "", err
	}

	if read != unsafe.Sizeof(str) || str.Length == 0 || str.Buffer == 0 {
		return "", nil
	}

	if int(str.Length) > maxReadStringBytes || str.Length%2 != 0 {
		return "", errUnsupportedProcessParameters
	}

	raw := make([]byte, str.Length)
	if err := windows.ReadProcessMemory(
		p.handle,
		str.Buffer,
		&raw[0],
		uintptr(len(raw)),
		&read,
	); err != nil {
		return "", err
	}

	if int(read) != len(raw) {
		return "", errUnsupportedProcessParameters
	}

	units := unsafe.Slice((*uint16)(unsafe.Pointer(&raw[0])), len(raw)/2)
	return string(utf16.Decode(units)), nil
}

func (p remoteProcess) readProcessEnvironment(
	paramsAddr uintptr,
	keys []string,
) (map[string]string, error) {
	envAddr, err := p.readUintptr(paramsAddr + paramsEnvironmentOffset)
	if err != nil || envAddr == 0 {
		return nil, err
	}

	envSize, _ := p.readUintptr(paramsAddr + paramsEnvironmentSizeOffset)
	if envSize == 0 || envSize > maxReadEnvBytes {
		return p.readProcessEnvironmentChunked(envAddr, keys)
	}

	raw := make([]byte, envSize)
	var read uintptr
	if err := windows.ReadProcessMemory(
		p.handle,
		envAddr,
		&raw[0],
		uintptr(len(raw)),
		&read,
	); err != nil {
		return nil, err
	}

	return parseUTF16Environment(raw[:read], keys), nil
}

func (p remoteProcess) readProcessEnvironmentChunked(
	envAddr uintptr,
	keys []string,
) (map[string]string, error) {
	var raw []byte
	chunk := make([]byte, envChunkBytes)
	scanFrom := 0

	for len(raw) < maxReadEnvBytes {
		var read uintptr
		err := windows.ReadProcessMemory(
			p.handle,
			envAddr+uintptr(len(raw)),
			&chunk[0],
			uintptr(len(chunk)),
			&read,
		)
		if read == 0 {
			if err != nil && len(raw) == 0 {
				return nil, err
			}

			break
		}

		raw = append(raw, chunk[:read]...)
		if hasUTF16DoubleNul(raw[scanFrom:]) {
			break
		}

		// Re-check the last 2 bytes of this chunk in case the double-NUL straddles chunks.
		if len(raw) >= 2 {
			scanFrom = (len(raw) - 2) &^ 1
		}

		if err != nil {
			break
		}
	}

	return parseUTF16Environment(raw, keys), nil
}

func hasUTF16DoubleNul(data []byte) bool {
	if len(data) < 4 {
		return false
	}

	units := unsafe.Slice((*uint16)(unsafe.Pointer(&data[0])), len(data)/2)
	for i := 0; i+1 < len(units); i++ {
		if units[i] == 0 && units[i+1] == 0 {
			return true
		}
	}

	return false
}

func parseUTF16Environment(data []byte, keys []string) map[string]string {
	if len(data) < 2 {
		return nil
	}

	units := unsafe.Slice((*uint16)(unsafe.Pointer(&data[0])), len(data)/2)
	var env map[string]string

	start := 0
	for i, unit := range units {
		if unit != 0 {
			continue
		}

		if i == start {
			break
		}

		entry := string(utf16.Decode(units[start:i]))
		start = i + 1

		key, value, ok := strings.Cut(entry, "=")
		if !ok || !slices.Contains(keys, key) {
			continue
		}

		if _, seen := env[key]; seen {
			continue
		}

		if env == nil {
			env = make(map[string]string, len(keys))
		}

		env[key] = strings.Clone(strings.TrimSpace(value))
	}

	return env
}

func splitWindowsCommandLine(cmdLine string) []string {
	ptr, err := windows.UTF16PtrFromString(cmdLine)
	if err != nil {
		return nil
	}

	var argc int32
	argv, err := windows.CommandLineToArgv(ptr, &argc)
	if err != nil {
		return nil
	}
	defer func() { _, _ = windows.LocalFree(windows.Handle(unsafe.Pointer(argv))) }()

	args := make([]string, argc)
	for i := range args {
		args[i] = windows.UTF16PtrToString(&argv[i][0])
	}

	return args
}

func cleanWindowsCWD(cwd string) string {
	if cwd == "" {
		return ""
	}

	return filepath.Clean(cwd)
}

func classifyWindowsError(op string, err error) error {
	if errors.Is(err, windows.ERROR_ACCESS_DENIED) {
		return &PermissionError{Path: op, Err: err}
	}

	return &TableError{Path: op, Err: err}
}
