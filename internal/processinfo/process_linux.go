//go:build linux

package processinfo

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

const (
	procRoot  = "/proc"
	maxUint32 = int(^uint32(0))

	processFileBufferSize      = 4096
	maxPooledProcessBufBytes   = 64 << 10
	decimalBase                = 10
	initialProcessSliceDivisor = 2
)

var (
	errEmptyBootIdentity       = errors.New("empty boot identity")
	errInvalidEffectiveUserID  = errors.New("effective user id outside uint32 range")
	errMissingCommandDelimiter = errors.New("missing command delimiter")
	errInvalidProcessID        = errors.New("invalid process id")
	errTruncatedStatRecord     = errors.New("truncated stat record")
	errInvalidProcessState     = errors.New("invalid process state")
	errInvalidParentProcessID  = errors.New("invalid parent process id")
	errInvalidProcessGroupID   = errors.New("invalid process group id")
	errInvalidForegroundGroup  = errors.New("invalid foreground process group id")
	errInvalidProcessStartTime = errors.New("invalid process start time")

	devTTYPrefix = []byte("/dev/tty")
	devPTSPrefix = []byte("/dev/pts/")

	bootIdentityMu    sync.Mutex
	cachedBootID      string
	processReaderPool = sync.Pool{
		New: func() any {
			return &linuxProcessReader{
				file: make([]byte, 0, processFileBufferSize),
				link: make([]byte, processFileBufferSize),
			}
		},
	}
)

type linuxProcessReader struct {
	file []byte
	link []byte
}

type linuxStatFields struct {
	state  []byte
	ppid   []byte
	pgrp   []byte
	ttpgid []byte
	start  []byte
}

// List returns a complete best-effort snapshot of processes owned by the
// effective user. Processes which exit while being read are skipped.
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

	boot, err := linuxBootIdentity()
	if err != nil {
		return nil, err
	}

	procDir, err := os.Open(procRoot)
	if err != nil {
		return nil, classifyProcessError(procRoot, err)
	}
	defer func() { _ = procDir.Close() }()

	names, err := procDir.Readdirnames(-1)
	if err != nil {
		return nil, classifyProcessError(procRoot, err)
	}

	euid := os.Geteuid()
	if euid < 0 || euid > maxUint32 {
		return nil, fmt.Errorf("%d: %w", euid, errInvalidEffectiveUserID)
	}

	uid := uint32(euid)

	return listLinuxProcessNames(ctx, int(procDir.Fd()), names, boot, uid, envKeys, includeEnv)
}

// Lookup returns the current-user process identified by pid. A false found
// result means the process does not exist or belongs to another user.
func Lookup(ctx context.Context, pid int) (Process, bool, error) {
	var zero Process
	if err := ctx.Err(); err != nil {
		return zero, false, fmt.Errorf("finding process context: %w", err)
	}

	if pid <= 0 {
		return zero, false, nil
	}

	boot, err := linuxBootIdentity()
	if err != nil {
		return zero, false, err
	}

	dir := filepath.Join(procRoot, strconv.Itoa(pid))

	info, err := os.Stat(dir)
	if err != nil {
		if isLinuxNotExist(err) {
			return zero, false, nil
		}

		return zero, false, classifyProcessError(dir, err)
	}

	stat, ok := info.Sys().(*syscall.Stat_t)
	if !ok || int(stat.Uid) != os.Geteuid() {
		return zero, false, nil
	}

	reader := borrowLinuxProcessReader()
	defer releaseLinuxProcessReader(reader)

	process, err := reader.read(dir, pid, boot, nil, nil)
	if err != nil {
		if isLinuxProcessExited(dir, pid, err) {
			return zero, false, nil
		}

		return zero, false, err
	}

	return process, true, nil
}

// StartIdentity returns a boot-qualified process start identity for pid.
func StartIdentity(ctx context.Context, pid int) string {
	process, found, err := Lookup(ctx, pid)
	if err != nil || !found {
		return ""
	}

	return process.StartIdentity
}

func CommandName(ctx context.Context, pid int) (string, error) {
	if pid <= 0 {
		return "", nil
	}

	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("checking context: %w", err)
	}

	data, err := os.ReadFile(fmt.Sprintf("%s/%d/comm", procRoot, pid))
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", nil
		}

		return "", fmt.Errorf("reading process command: %w", err)
	}

	return strings.TrimSpace(string(data)), nil
}

func linuxBootIdentity() (string, error) {
	bootIdentityMu.Lock()
	if cachedBootID != "" {
		boot := cachedBootID
		bootIdentityMu.Unlock()

		return boot, nil
	}
	bootIdentityMu.Unlock()

	path := filepath.Join(procRoot, "sys", "kernel", "random", "boot_id")

	bootID, err := os.ReadFile(path)
	if err != nil {
		return "", classifyProcessError(path, err)
	}

	boot := strings.TrimSpace(string(bootID))
	if boot == "" {
		return "", &TableError{Path: path, Err: errEmptyBootIdentity}
	}

	bootIdentityMu.Lock()
	cachedBootID = boot
	bootIdentityMu.Unlock()

	return boot, nil
}

func (r *linuxProcessReader) read(
	dir string,
	pid int,
	boot string,
	envKeys []string,
	includeEnv func(Process) bool,
) (Process, error) {
	var before unix.Stat_t
	if err := statLinuxProcess(dir, &before); err != nil {
		return Process{}, classifyProcessError(dir, err)
	}

	euid := os.Geteuid()
	if euid < 0 || euid > maxUint32 {
		return Process{}, fmt.Errorf("%d: %w", euid, errInvalidEffectiveUserID)
	}

	dirFD, err := openLinuxProcessDir(unix.AT_FDCWD, dir)
	if err != nil {
		return Process{}, classifyProcessError(dir, err)
	}
	defer func() { _ = unix.Close(dirFD) }()

	return r.readEntryAt(
		unix.AT_FDCWD,
		dir,
		dirFD,
		pid,
		boot,
		&before,
		uint32(euid),
		envKeys,
		includeEnv,
	)
}

func (r *linuxProcessReader) readEntryAt(
	parentFD int,
	entryName string,
	dirFD int,
	pid int,
	boot string,
	before *unix.Stat_t,
	uid uint32,
	envKeys []string,
	includeEnv func(Process) bool,
) (Process, error) {
	data, err := r.readFileAt(dirFD, "stat")
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return Process{}, fmt.Errorf("read process stat: %w", err)
		}

		return Process{}, classifyProcessError(entryName+"/stat", err)
	}

	info, err := parseLinuxStatBytes(data)
	if err != nil {
		return Process{}, &TableError{Path: entryName + "/stat", Err: err}
	}

	info.PID = pid
	info.StartIdentity = boot + ":" + info.StartIdentity
	info.Executable = r.readLinkAt(dirFD, "exe")

	if tty := r.readLinkAtBytes(dirFD, "fd/0"); isLinuxTTYBytes(tty) {
		info.TTY = string(tty)
	}

	if args, err := r.readFileAt(dirFD, "cmdline"); err == nil {
		info.Args = splitLinuxArgs(args)
	}

	wantDetail := includeEnv == nil || includeEnv(info)
	if wantDetail {
		info.CWD = r.readLinkAt(dirFD, "cwd")
		if len(envKeys) > 0 {
			info.Env = r.readEnvironmentAt(dirFD, "environ", envKeys)
		}
	}

	var after unix.Stat_t
	if err := fstatatLinuxProcess(parentFD, entryName, &after); err != nil {
		return Process{}, classifyProcessError(entryName, err)
	}

	if !sameOwnedLinuxProcess(before, &after, uid) {
		return Process{}, fmt.Errorf(
			"process identity changed at %s: %w",
			entryName,
			os.ErrNotExist,
		)
	}

	return info, nil
}

func sameOwnedLinuxProcess(before *unix.Stat_t, after *unix.Stat_t, uid uint32) bool {
	return before.Dev == after.Dev && before.Ino == after.Ino && after.Uid == uid
}

func statLinuxProcess(dir string, stat *unix.Stat_t) error {
	return fstatatLinuxProcess(unix.AT_FDCWD, dir, stat)
}

func fstatatLinuxProcess(dirFD int, name string, stat *unix.Stat_t) error {
	for {
		err := unix.Fstatat(dirFD, name, stat, 0)
		if err == nil {
			return nil
		}

		if !errors.Is(err, unix.EINTR) {
			return &os.PathError{Op: "stat", Path: name, Err: err}
		}
	}
}

func openLinuxProcessDir(dirFD int, name string) (int, error) {
	for {
		fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
		if err == nil {
			return fd, nil
		}

		if !errors.Is(err, unix.EINTR) {
			return -1, &os.PathError{Op: "open", Path: name, Err: err}
		}
	}
}

func (r *linuxProcessReader) readEnvironment(path string, keys []string) map[string]string {
	return r.readEnvironmentAt(unix.AT_FDCWD, path, keys)
}

func (r *linuxProcessReader) readEnvironmentAt(
	dirFD int,
	name string,
	keys []string,
) map[string]string {
	data, err := r.readFileAt(dirFD, name)
	if err != nil {
		return nil
	}

	return parseEnvironment(data, keys)
}

func (r *linuxProcessReader) readFileAt(dirFD int, name string) ([]byte, error) {
	fd, err := openLinuxProcessFileAt(dirFD, name)
	if err != nil {
		return nil, err
	}

	// Closing a read-only process file has no pending writes to finalize.
	defer func() { _ = unix.Close(fd) }()

	if r.file == nil {
		r.file = make([]byte, 0, processFileBufferSize)
	}

	data := r.file[:0]

	for {
		if len(data) == cap(data) {
			data = append(data, 0)[:len(data)]
		}

		n, readErr := unix.Read(fd, data[len(data):cap(data)])
		if errors.Is(readErr, unix.EINTR) {
			continue
		}

		if readErr != nil {
			return nil, &os.PathError{Op: "read", Path: name, Err: readErr}
		}

		if n <= 0 {
			break
		}

		data = data[:len(data)+n]
	}

	// The next read reuses this buffer, so callers copy what they keep.
	r.file = data[:0]

	return data, nil
}

func openLinuxProcessFileAt(dirFD int, name string) (int, error) {
	for {
		fd, err := unix.Openat(dirFD, name, unix.O_RDONLY|unix.O_CLOEXEC, 0)
		if err == nil {
			return fd, nil
		}

		if !errors.Is(err, unix.EINTR) {
			return -1, &os.PathError{Op: "open", Path: name, Err: err}
		}
	}
}

func (r *linuxProcessReader) readLinkAtBytes(dirFD int, name string) []byte {
	if r.link == nil {
		r.link = make([]byte, processFileBufferSize)
	}

	for {
		n, err := unix.Readlinkat(dirFD, name, r.link)
		if errors.Is(err, unix.EINTR) {
			continue
		}

		if err != nil || n < 0 {
			return nil
		}

		if n < len(r.link) {
			return r.link[:n]
		}

		r.link = make([]byte, len(r.link)+processFileBufferSize)
	}
}

func (r *linuxProcessReader) readLinkAt(dirFD int, name string) string {
	data := r.readLinkAtBytes(dirFD, name)
	if len(data) == 0 {
		return ""
	}

	return string(data)
}

func borrowLinuxProcessReader() *linuxProcessReader {
	reader, ok := processReaderPool.Get().(*linuxProcessReader)
	if !ok {
		return &linuxProcessReader{
			file: make([]byte, 0, processFileBufferSize),
			link: make([]byte, processFileBufferSize),
		}
	}

	return reader
}

func releaseLinuxProcessReader(reader *linuxProcessReader) {
	if cap(reader.file) > maxPooledProcessBufBytes {
		reader.file = nil
	} else {
		reader.file = reader.file[:0]
	}

	if cap(reader.link) > maxPooledProcessBufBytes {
		reader.link = nil
	}

	processReaderPool.Put(reader)
}

func isLinuxTTYBytes(path []byte) bool {
	return bytes.HasPrefix(path, devPTSPrefix) || bytes.HasPrefix(path, devTTYPrefix)
}

func splitLinuxArgs(data []byte) []string {
	// setproctitle pads the rewritten argv area with trailing NUL bytes.
	trimmed := bytes.TrimRight(data, "\x00")
	if len(trimmed) == 0 {
		return nil
	}

	if bytes.IndexByte(trimmed, 0) < 0 {
		return []string{string(trimmed)}
	}

	return strings.Split(string(trimmed), "\x00")
}

func parsePositivePID(name string) (int, bool) {
	if len(name) == 0 {
		return 0, false
	}

	pid := 0

	for i := range len(name) {
		c := name[i]
		if c < '0' || c > '9' {
			return 0, false
		}

		pid = pid*decimalBase + int(c-'0')
	}

	return pid, pid > 0
}

func listLinuxProcessNames(
	ctx context.Context,
	procFD int,
	names []string,
	boot string,
	uid uint32,
	envKeys []string,
	includeEnv func(Process) bool,
) ([]Process, error) {
	processes := make([]Process, 0, len(names)/initialProcessSliceDivisor)

	reader := borrowLinuxProcessReader()
	defer releaseLinuxProcessReader(reader)

	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("process listing context: %w", err)
		}

		process, ok, err := readLinuxProcessByName(
			reader,
			procFD,
			name,
			boot,
			uid,
			envKeys,
			includeEnv,
		)
		if err != nil {
			return nil, err
		}

		if ok {
			processes = append(processes, process)
		}
	}

	return processes, nil
}

func readLinuxProcessByName(
	reader *linuxProcessReader,
	procFD int,
	name string,
	boot string,
	uid uint32,
	envKeys []string,
	includeEnv func(Process) bool,
) (Process, bool, error) {
	pid, ok := parsePositivePID(name)
	if !ok {
		return Process{}, false, nil
	}

	var before unix.Stat_t
	if err := fstatatLinuxProcess(procFD, name, &before); err != nil {
		if isLinuxNotExist(err) {
			return Process{}, false, nil
		}

		return Process{}, false, classifyProcessError(procRoot+"/"+name, err)
	}

	if before.Uid != uid || before.Mode&unix.S_IFMT != unix.S_IFDIR {
		return Process{}, false, nil
	}

	dirFD, err := openLinuxProcessDir(procFD, name)
	if err != nil {
		if isLinuxNotExist(err) {
			return Process{}, false, nil
		}

		return Process{}, false, classifyProcessError(procRoot+"/"+name, err)
	}

	process, err := reader.readEntryAt(
		procFD,
		name,
		dirFD,
		pid,
		boot,
		&before,
		uid,
		envKeys,
		includeEnv,
	)
	_ = unix.Close(dirFD)

	if err != nil {
		if isLinuxProcessExited(procRoot+"/"+name, pid, err) {
			return Process{}, false, nil
		}

		return Process{}, false, err
	}

	return process, true, nil
}

func parseLinuxStat(stat string) (Process, error) {
	return parseLinuxStatBytes([]byte(stat))
}

func nextASCIIField(data []byte, pos int) ([]byte, int, bool) {
	for pos < len(data) && isASCIIWhitespace(data[pos]) {
		pos++
	}

	if pos >= len(data) {
		return nil, pos, false
	}

	start := pos
	for pos < len(data) && !isASCIIWhitespace(data[pos]) {
		pos++
	}

	return data[start:pos], pos, true
}

func scanLinuxStatFields(tail []byte) (linuxStatFields, bool) {
	const (
		stateIndex  = 0
		ppidIndex   = 1
		pgrpIndex   = 2
		ttpgidIndex = 5
		startIndex  = 19
	)

	var fields linuxStatFields

	fieldIdx := 0
	for pos := 0; fieldIdx <= startIndex; fieldIdx++ {
		field, next, ok := nextASCIIField(tail, pos)
		if !ok {
			return fields, false
		}

		pos = next

		switch fieldIdx {
		case stateIndex:
			fields.state = field
		case ppidIndex:
			fields.ppid = field
		case pgrpIndex:
			fields.pgrp = field
		case ttpgidIndex:
			fields.ttpgid = field
		case startIndex:
			fields.start = field
		}
	}

	return fields, true
}

func parseLinuxStatBytes(stat []byte) (Process, error) {
	pid, name, tail, err := parseLinuxStatHeaderBytes(stat)
	if err != nil {
		return Process{}, err
	}

	fields, ok := scanLinuxStatFields(tail)
	if !ok {
		return Process{}, errTruncatedStatRecord
	}

	if len(fields.state) != 1 {
		return Process{}, errInvalidProcessState
	}

	ppid, err := parseNonNegativeIntBytes(fields.ppid)
	if err != nil {
		return Process{}, errInvalidParentProcessID
	}

	pgrp, err := parseNonNegativeIntBytes(fields.pgrp)
	if err != nil {
		return Process{}, errInvalidProcessGroupID
	}

	ttpgid, err := parseSignedIntBytes(fields.ttpgid)
	if err != nil || ttpgid < -1 {
		return Process{}, errInvalidForegroundGroup
	}

	if _, err := parseUint64Bytes(fields.start); err != nil {
		return Process{}, errInvalidProcessStartTime
	}

	return Process{
		PID:            pid,
		Name:           string(name),
		PPID:           ppid,
		ProcessGroupID: pgrp,
		Foreground:     ttpgid > 0 && pgrp == ttpgid,
		StartIdentity:  string(fields.start),
		Executable:     "",
		CWD:            "",
		TTY:            "",
		Env:            nil,
		Args:           nil,
	}, nil
}

func parseLinuxStatHeaderBytes(stat []byte) (int, []byte, []byte, error) {
	openParen := bytes.IndexByte(stat, '(')
	closeParen := bytes.LastIndexByte(stat, ')')

	if openParen <= 0 || closeParen < openParen || closeParen+2 >= len(stat) {
		return 0, nil, nil, errMissingCommandDelimiter
	}

	pidField := bytes.TrimSpace(stat[:openParen])

	pid, err := parseNonNegativeIntBytes(pidField)
	if err != nil || pid <= 0 {
		return 0, nil, nil, errInvalidProcessID
	}

	return pid, stat[openParen+1 : closeParen], stat[closeParen+2:], nil
}

func isASCIIWhitespace(b byte) bool {
	return b == ' ' || b == '\t' || b == '\n' || b == '\r' || b == '\v' || b == '\f'
}

func parseNonNegativeIntBytes(b []byte) (int, error) {
	v, err := parseUint64Bytes(b)
	if err != nil || v > uint64(^uint(0)>>1) {
		return 0, errInvalidProcessID
	}

	return int(v), nil
}

func parseSignedIntBytes(b []byte) (int, error) {
	if len(b) == 0 {
		return 0, errInvalidForegroundGroup
	}

	if b[0] == '-' {
		v, err := parseUint64Bytes(b[1:])
		if err != nil || v > uint64(^uint(0)>>1) {
			return 0, errInvalidForegroundGroup
		}

		return -int(v), nil
	}

	return parseNonNegativeIntBytes(b)
}

func parseUint64Bytes(b []byte) (uint64, error) {
	if len(b) == 0 {
		return 0, errInvalidProcessStartTime
	}

	var value uint64

	for _, c := range b {
		if c < '0' || c > '9' {
			return 0, errInvalidProcessStartTime
		}

		digit := uint64(c - '0')
		if value > (^uint64(0)-digit)/decimalBase {
			return 0, errInvalidProcessStartTime
		}

		value = value*decimalBase + digit
	}

	return value, nil
}

func classifyProcessError(path string, err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return err
	}

	if errors.Is(err, os.ErrPermission) {
		return &PermissionError{Path: path, Err: err}
	}

	return &TableError{Path: path, Err: err}
}

func isLinuxNotExist(err error) bool {
	return errors.Is(err, os.ErrNotExist) || errors.Is(err, syscall.ESRCH)
}

func isLinuxProcessExited(dir string, pid int, err error) bool {
	if isLinuxNotExist(err) {
		return true
	}

	if _, statErr := os.Stat(dir); statErr != nil && isLinuxNotExist(statErr) {
		return true
	}

	return errors.Is(syscall.Kill(pid, 0), syscall.ESRCH)
}
