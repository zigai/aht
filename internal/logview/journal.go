package logview

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os/exec"
	"slices"
	"strconv"
	"strings"
	"time"
)

const (
	DefaultLines     = 50
	MaxLines         = 100000
	maxRecordBytes   = 4 << 20
	maxStderrBytes   = 64 << 10
	journalctl       = "journalctl"
	commandWaitDelay = time.Second
)

var (
	errStopReading  = errors.New("enough log records read")
	ErrInvalidLines = errors.New("lines must not be negative")
)

// Options controls which records Display reads and how it renders them.
//
//exhaustruct:optional
type Options struct {
	Raw      bool
	Pretty   bool
	Watch    bool
	Color    bool
	Verbose  bool
	Relative bool
	UTC      bool
	NoWrap   bool
	Width    int
	Lines    int
	All      bool
	Filter   Filter
}

// Runner streams the stdout lines of one journalctl invocation to handle.
// When handle returns an error, the runner stops journalctl and returns it.
type Runner interface {
	Stream(ctx context.Context, args []string, handle func(line []byte) error) error
}

// Journal reads a systemd user unit's records from journald.
type Journal struct {
	Unit   string
	Runner Runner
}

// ExecRunner runs the journalctl executable.
type ExecRunner struct{}

type display struct {
	journal    Journal
	output     io.Writer
	warnings   io.Writer
	opts       Options
	styles     Styles
	lineNumber int
}

type match struct {
	record  Record
	encoded []byte
}

type boundedBuffer struct {
	buffer bytes.Buffer
	limit  int
}

// Command is the journalctl invocation that shows the unit's records.
func (j Journal) Command() []string {
	return []string{journalctl, "--user", "--unit=" + j.Unit}
}

// Display writes the journal's records to output and warnings about skipped
// records to warnings. With Watch it keeps following until ctx ends.
func (j Journal) Display(
	ctx context.Context,
	output io.Writer,
	warnings io.Writer,
	opts Options,
) error {
	view := &display{
		journal:    j,
		output:     output,
		warnings:   warnings,
		opts:       opts,
		styles:     newStyles(opts, time.Now()),
		lineNumber: 0,
	}

	if !opts.All && opts.Lines < 0 {
		return fmt.Errorf("%w: %d", ErrInvalidLines, opts.Lines)
	}

	if !opts.All && opts.Lines == 0 {
		if !opts.Watch {
			return nil
		}

		return view.follow(ctx, "")
	}

	var (
		cursor string
		err    error
	)

	if opts.All {
		cursor, err = view.showAll(ctx)
	} else {
		cursor, err = view.showRecent(ctx)
	}

	if err != nil {
		return suppressCanceledWatch(ctx, opts, err)
	}

	if !opts.Watch {
		return nil
	}

	return view.follow(ctx, cursor)
}

func suppressCanceledWatch(ctx context.Context, opts Options, err error) error {
	if opts.Watch && ctx.Err() != nil {
		return nil //nolint:nilerr // Ending a watch is how the user stops it.
	}

	return err
}

func (d *display) baseArgs() []string {
	return []string{"--user", "--unit=" + d.journal.Unit, "--output=json", "--no-pager", "--quiet"}
}

// historyArgs narrows history reads to --since; Since is floored to whole
// seconds so the in-process filter still decides the boundary.
func (d *display) historyArgs() []string {
	args := d.baseArgs()
	if since := d.opts.Filter.Since; !since.IsZero() {
		args = append(args, "--since=@"+strconv.FormatInt(since.Unix(), 10))
	}

	return args
}

func (d *display) showAll(ctx context.Context) (string, error) {
	cursor := ""

	err := d.journal.Runner.Stream(ctx, d.historyArgs(), func(line []byte) error {
		record, encoded, ok := d.decode(line)
		if !ok {
			return nil
		}

		cursor = record.cursor
		if !d.opts.Filter.match(record, encoded) {
			return nil
		}

		return d.emit(record, encoded)
	})
	if err != nil {
		return "", fmt.Errorf("read tracker logs: %w", err)
	}

	return cursor, nil
}

// showRecent reads newest first and stops once it has the requested count.
func (d *display) showRecent(ctx context.Context) (string, error) {
	args := append(d.historyArgs(), "--reverse")
	if d.opts.Filter.zero() {
		args = append(args, "--lines="+strconv.Itoa(d.opts.Lines))
	}

	cursor := ""
	matches := make([]match, 0, min(d.opts.Lines, DefaultLines))

	err := d.journal.Runner.Stream(ctx, args, func(line []byte) error {
		record, encoded, ok := d.decode(line)
		if !ok {
			return nil
		}

		if cursor == "" {
			cursor = record.cursor
		}

		if d.opts.Filter.match(record, encoded) {
			matches = append(matches, match{record: record, encoded: encoded})
		}

		if len(matches) >= d.opts.Lines {
			return errStopReading
		}

		return nil
	})
	if err != nil && !errors.Is(err, errStopReading) {
		return "", fmt.Errorf("read tracker logs: %w", err)
	}

	slices.Reverse(matches)

	if err := d.emitMatches(ctx, matches); err != nil {
		return "", err
	}

	return cursor, nil
}

func (d *display) emitMatches(ctx context.Context, matches []match) error {
	records := make([]Record, 0, len(matches))
	for _, item := range matches {
		records = append(records, item.record)
	}

	if !d.opts.Watch && !d.opts.Relative && !d.opts.Raw &&
		sameDay(records, d.styles.now, d.styles.location) {
		d.styles.shortTime = true
	}

	for _, item := range matches {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("read tracker logs: %w", err)
		}

		if err := d.emit(item.record, item.encoded); err != nil {
			return err
		}
	}

	return nil
}

func (d *display) follow(ctx context.Context, cursor string) error {
	args := append(d.baseArgs(), "--follow")
	if cursor != "" {
		args = append(args, "--after-cursor="+cursor, "--no-tail")
	} else {
		args = append(args, "--lines=0")
	}

	err := d.journal.Runner.Stream(ctx, args, func(line []byte) error {
		record, encoded, ok := d.decode(line)
		if !ok || !d.opts.Filter.match(record, encoded) {
			return nil
		}

		return d.emit(record, encoded)
	})
	if err != nil && ctx.Err() == nil {
		return fmt.Errorf("follow tracker logs: %w", err)
	}

	return nil
}

// decode returns the record and, when --grep or --json needs it, its JSON
// form. Malformed entries are reported and skipped.
func (d *display) decode(line []byte) (Record, []byte, bool) {
	d.lineNumber++

	record, err := DecodeJournalEntry(line)
	if err != nil {
		d.warn("malformed")

		return Record{}, nil, false
	}

	if !d.opts.Raw && d.opts.Filter.Grep == nil {
		return record, nil, true
	}

	encoded, err := record.EncodeJSON()
	if err != nil {
		d.warn("unencodable")

		return Record{}, nil, false
	}

	return record, encoded, true
}

func (d *display) warn(reason string) {
	_, _ = fmt.Fprintf(d.warnings, "warning: omitted %s log record %d\n", reason, d.lineNumber)
}

func (d *display) emit(record Record, encoded []byte) error {
	var line []byte

	switch {
	case !d.opts.Raw:
		line = []byte(d.styles.render(record) + "\n")
	case d.opts.Pretty:
		var indented bytes.Buffer
		if err := json.Indent(&indented, encoded, "", "  "); err != nil {
			return fmt.Errorf("indent log record: %w", err)
		}

		line = append(indented.Bytes(), '\n')
	default:
		line = append(slices.Clip(encoded), '\n')
	}

	written, err := d.output.Write(line)
	if err == nil && written != len(line) {
		err = io.ErrShortWrite
	}

	if err != nil {
		return fmt.Errorf("write log output: %w", err)
	}

	return nil
}

func (ExecRunner) Stream(ctx context.Context, args []string, handle func(line []byte) error) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	stderr := &boundedBuffer{buffer: bytes.Buffer{}, limit: maxStderrBytes}
	cmd := exec.CommandContext(runCtx, journalctl, args...)
	cmd.Stderr = stderr
	cmd.WaitDelay = commandWaitDelay

	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return fmt.Errorf("open journalctl output: %w", err)
	}

	if err := cmd.Start(); err != nil {
		return fmt.Errorf("start journalctl: %w", err)
	}

	handleErr := scanLines(stdout, handle)
	if handleErr != nil {
		cancel()
	}

	waitErr := cmd.Wait()

	switch {
	case handleErr != nil:
		return handleErr
	case ctx.Err() != nil:
		return fmt.Errorf("journalctl: %w", ctx.Err())
	case waitErr != nil:
		message := strings.TrimSpace(stderr.buffer.String())
		if message == "" {
			return fmt.Errorf("journalctl: %w", waitErr)
		}

		return fmt.Errorf("journalctl: %w: %s", waitErr, message)
	default:
		return nil
	}
}

func scanLines(input io.Reader, handle func(line []byte) error) error {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 0, bufio.MaxScanTokenSize), maxRecordBytes)

	for scanner.Scan() {
		if line := scanner.Bytes(); len(bytes.TrimSpace(line)) > 0 {
			if err := handle(line); err != nil {
				return err
			}
		}
	}

	if err := scanner.Err(); err != nil {
		return fmt.Errorf("read journalctl output: %w", err)
	}

	return nil
}

func (b *boundedBuffer) Write(data []byte) (int, error) {
	if remaining := b.limit - b.buffer.Len(); remaining > 0 {
		b.buffer.Write(data[:min(len(data), remaining)])
	}

	return len(data), nil
}
