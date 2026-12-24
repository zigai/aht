package reporting

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/internal/harness/adapters"

	"github.com/zigai/aht/v2/internal/processinfo"

	"github.com/zigai/aht/v2/pkg/mux/drivers"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	IgnoreReasonPayloadMismatch IgnoreReason = "payload_mismatch"
	IgnoreReasonSessionTeardown IgnoreReason = "session_teardown"
)

//exhaustruct:optional
type Options struct {
	DetailObservedAt string
	Detail           string
	Reporter         string
	ReporterVersion  int
	MultiSession     bool
	Harness          string
	Presence         string
	Activity         string
	Lifecycle        string
	SessionID        string
	SessionPath      string
	CWD              string
	CWDAuto          bool
	ProjectRoot      string
	PID              int
	PPID             int
	ProcessGroupID   int
	StartIdentity    string
	Executable       string
	TTY              string
	Event            string
	ObservedAt       string
	Sequence         string
	Attributes       []string
	RawStdin         bool
	RawDefaultsOnly  bool
	NoTmux           bool
	ResumeCommand    []string
	Evidence         string
}

// IgnoreReason says why a hook report is dropped before it reaches the registry.
type IgnoreReason string

type Result struct {
	Harness registry.Harness
	//exhaustruct:optional
	Observation registry.Observation
	//exhaustruct:optional
	Ignored IgnoreReason
}

type reportState struct {
	presence   registry.Presence
	activity   registry.Activity
	lifecycle  registry.NativeLifecycle
	observedAt time.Time
}

type reportPreparation struct {
	harnessID  registry.Harness
	opts       Options
	runtime    Runtime
	attrs      map[string]string
	rawPayload json.RawMessage
	state      reportState
}

type Runtime struct {
	Location  registry.Location
	Processes []processinfo.Process

	//exhaustruct:optional
	DefaultObservedAt time.Time
}

func ApplyHarnessEnv(opts *Options) {
	harnessID, err := adapters.Parse(opts.Harness)
	if err != nil {
		return
	}

	if opts.SessionID == "" {
		opts.SessionID = firstEnv(adapters.EnvNames(harnessID, harness.EnvSessionID)...)
	}

	if opts.SessionPath == "" {
		opts.SessionPath = firstEnv(adapters.EnvNames(harnessID, harness.EnvSessionPath)...)
	}

	if opts.PID <= 0 {
		opts.PID = firstEnvInt(adapters.EnvNames(harnessID, harness.EnvPID)...)
	}

	if opts.Event == "" {
		opts.Event = firstEnv(adapters.EnvNames(harnessID, harness.EnvEvent)...)
	}
}

func CollectRuntime(ctx context.Context, pid int, noTmux bool) Runtime {
	return Runtime{Location: collectLocation(ctx, noTmux), Processes: processAncestors(ctx, pid)}
}

func Prepare(
	stdin io.Reader,
	opts Options,
	runtime Runtime,
) (Result, error) {
	harnessID, attrs, err := parseReportTarget(opts)
	if err != nil {
		return Result{}, err
	}

	if err := validateEvidenceFlags(opts); err != nil {
		return Result{}, err
	}

	rawPayload, defaultsPayload, err := readStdinPayloadData(
		stdin, harnessID,
		opts.RawStdin,
		opts.RawDefaultsOnly,
	)
	if err != nil {
		return Result{}, err
	}

	if !adapters.PayloadCompatible(harnessID, defaultsPayload) {
		return Result{Harness: harnessID, Ignored: IgnoreReasonPayloadMismatch}, nil
	}

	defaults, err := adapters.PayloadDefaults(harnessID, defaultsPayload)
	if err != nil {
		return Result{}, fmt.Errorf("derive payload defaults: %w", err)
	}

	prep := reportPreparation{
		harnessID:  harnessID,
		opts:       opts,
		runtime:    runtime,
		attrs:      attrs,
		rawPayload: rawPayload,
		state: reportState{
			presence:   "",
			activity:   "",
			lifecycle:  "",
			observedAt: time.Time{},
		},
	}

	prep.opts.ProjectRoot = prep.resolveProjectRoot(defaults)
	prep.applyPayloadDefaults(defaults)

	teardown, err := adapters.IsTeardownPayload(prep.harnessID, prep.opts.Event, defaultsPayload)
	if err != nil {
		return Result{}, fmt.Errorf("classify teardown payload: %w", err)
	}

	if teardown {
		return Result{Harness: prep.harnessID, Ignored: IgnoreReasonSessionTeardown}, nil
	}

	prep.applyRuntimeDefaults()
	prep.translateLifecycle()

	if err := prep.normalizeState(); err != nil {
		return Result{}, err
	}

	prep.state.activity, err = adapters.ActivityFromPayload(
		prep.harnessID,
		prep.opts.Event,
		prep.state.activity,
		defaultsPayload,
		prep.state.observedAt,
	)
	if err != nil {
		return Result{}, fmt.Errorf("derive payload activity: %w", err)
	}

	observation, err := prep.buildObservation()
	if err != nil {
		return Result{}, err
	}

	observation = adapters.PrepareObservation(observation)
	if err := prep.applyDetail(&observation); err != nil {
		return Result{}, err
	}

	return Result{Harness: prep.harnessID, Observation: observation}, nil
}

func validateEvidenceFlags(opts Options) error {
	if !strings.EqualFold(opts.Evidence, "process") {
		if opts.StartIdentity != "" || opts.PPID != 0 || opts.ProcessGroupID != 0 ||
			opts.Executable != "" || opts.TTY != "" {
			return invalidInput(errNativeProcessFlags)
		}

		return nil
	}

	// A sighting carries no listing, but --cwd describes the process itself
	// when --start-identity supplies the rest of its identity.
	explicitCWD := opts.CWD != "" && !opts.CWDAuto && opts.StartIdentity == ""
	if explicitCWD || opts.ProjectRoot != "" || len(opts.ResumeCommand) > 0 {
		return invalidInput(errProcessEvidenceListing)
	}

	return nil
}

func parseReportSequence(value string) (uint64, bool, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return 0, false, nil
	}

	sequence, err := strconv.ParseUint(value, 10, 64)
	if err != nil {
		return 0, false, fmt.Errorf("parsing sequence: %w", err)
	}

	return sequence, true, nil
}

func parseReportTarget(opts Options) (registry.Harness, map[string]string, error) {
	if opts.RawStdin && opts.RawDefaultsOnly {
		return "", nil, invalidInput(errConflictingReportStdin)
	}

	if strings.TrimSpace(opts.Harness) == "" {
		return "", nil, invalidInput(errMissingReportHarness)
	}

	harnessID, err := adapters.Parse(opts.Harness)
	if err != nil {
		return "", nil, invalidInput(fmt.Errorf("normalizing harness: %w", err))
	}

	attrs, err := parseAttributes(opts.Attributes)
	if err != nil {
		return "", nil, invalidInput(err)
	}

	return harnessID, attrs, nil
}

func (p *reportPreparation) translateLifecycle() {
	if strings.EqualFold(p.opts.Evidence, "process") {
		return
	}

	translated := adapters.LifecycleFor(p.harnessID, p.opts.Event, p.attrs)

	p.opts.Event = translated.Event
	if p.opts.Lifecycle == "" {
		p.opts.Lifecycle = string(translated.Lifecycle)
	}

	if p.opts.Presence == "" {
		p.opts.Presence = string(translated.Presence)
	}
}

func (p *reportPreparation) normalizeState() error {
	presence, err := registry.ParsePresence(p.opts.Presence)
	if err != nil {
		return invalidInput(fmt.Errorf("normalize presence: %w", err))
	}

	activity, err := registry.ParseActivity(p.opts.Activity)
	if err != nil {
		return invalidInput(fmt.Errorf("normalize activity: %w", err))
	}

	if presence == registry.PresenceGone && activity != "" {
		return invalidInput(errGonePresenceActivity)
	}

	lifecycle, err := normalizeReportLifecycle(p.opts.Lifecycle)
	if err != nil {
		return invalidInput(err)
	}

	if lifecycle == registry.NativeLifecycleEnd && activity != "" {
		return invalidInput(errGonePresenceActivity)
	}

	observedAt, err := parseObservedAt(p.opts.ObservedAt)
	if err != nil {
		return invalidInput(err)
	}

	if observedAt.IsZero() {
		observedAt = p.runtime.DefaultObservedAt
	}

	if observedAt.IsZero() {
		observedAt = time.Now().UTC()
	}

	p.state = reportState{
		presence:   presence,
		activity:   activity,
		lifecycle:  lifecycle,
		observedAt: observedAt,
	}

	return nil
}

func (p *reportPreparation) buildObservation() (registry.Observation, error) {
	sequence, sequenceSet, err := parseReportSequence(p.opts.Sequence)
	if err != nil {
		return registry.Observation{}, invalidInput(err)
	}

	if !p.hasIdentity() {
		return registry.Observation{}, invalidInput(errMissingReportIdentity)
	}

	identity := registry.ObservationIdentity{
		CWD:         "",
		Attributes:  nil,
		SessionID:   p.opts.SessionID,
		SessionPath: p.opts.SessionPath,
	}

	var observation registry.Observation

	if strings.EqualFold(p.opts.Evidence, "process") {
		observation, err = p.processObservation(identity, sequenceSet)
		if err != nil {
			return registry.Observation{}, err
		}
	} else {
		observation = p.nativeObservation(identity)
		if sequenceSet {
			observation.Report().Reporter.Sequence = &sequence
		}
	}

	if p.opts.CWD != "" || p.opts.ProjectRoot != "" || len(p.opts.ResumeCommand) > 0 {
		observation.SetListing(
			&registry.Listing{
				ResumeCommand: append([]string(nil), p.opts.ResumeCommand...),
				CWD:           p.opts.CWD,
				ProjectRoot:   p.opts.ProjectRoot,
			},
		)
	}

	return observation, nil
}

func (p *reportPreparation) hasIdentity() bool {
	return p.state.presence != "" || p.state.activity != "" || p.state.lifecycle != "" ||
		p.opts.Event != "" ||
		p.opts.SessionID != "" ||
		p.opts.SessionPath != ""
}

func (p *reportPreparation) processObservation(
	identity registry.ObservationIdentity,
	sequenceSet bool,
) (registry.Observation, error) {
	if p.opts.PID <= 0 {
		return registry.Observation{}, invalidInput(errProcessEvidenceIdentity)
	}

	if p.state.activity != "" {
		return registry.Observation{}, invalidInput(errProcessEvidenceActivity)
	}

	if sequenceSet {
		return registry.Observation{}, invalidInput(errProcessEvidenceSequence)
	}

	process := processEvidenceIdentity(p.opts, p.runtime.Processes)
	if process == nil || !process.Complete() {
		return registry.Observation{}, invalidInput(errProcessEvidenceIdentity)
	}

	present := p.state.presence != registry.PresenceGone

	return registry.Observation{
		Harness:  p.harnessID,
		At:       p.state.observedAt,
		Subject:  identity,
		Evidence: &registry.Sighting{Process: *process, Present: present},
	}, nil
}

func (p *reportPreparation) applyDetail(observation *registry.Observation) error {
	if p.opts.Detail != "" {
		if observation.Report() == nil {
			return invalidInput(
				fmt.Errorf("%w: detail requires a native report", registry.ErrInvalidObservation),
			)
		}

		detail := registry.ActivityDetail(p.opts.Detail)
		if p.opts.Detail == "clear" {
			detail = ""
		}

		if detail != "" && !detail.ValidFor(p.state.activity) {
			return invalidInput(
				fmt.Errorf("%w: detail does not match activity", registry.ErrInvalidObservation),
			)
		}

		observation.Report().Detail = &detail
	}

	return applyReportDetailTimestamp(observation, p.opts.DetailObservedAt, p.state.observedAt)
}

func applyReportDetailTimestamp(
	observation *registry.Observation,
	timestamp string,
	observedAt time.Time,
) error {
	if timestamp != "" {
		detailAt, err := parseObservedAt(timestamp)
		if err != nil || detailAt.IsZero() || detailAt.After(observedAt) {
			return invalidInput(
				fmt.Errorf("%w: invalid detail timestamp", registry.ErrInvalidObservation),
			)
		}

		if observation.Report() == nil || observation.Report().Detail == nil ||
			*observation.Report().Detail == "" {
			return invalidInput(
				fmt.Errorf(
					"%w: detail timestamp requires specific detail",
					registry.ErrInvalidObservation,
				),
			)
		}

		observation.Report().DetailObservedAt = &detailAt
	}

	return nil
}

func (p *reportPreparation) nativeObservation(
	identity registry.ObservationIdentity,
) registry.Observation {
	observation := registry.Observation{
		Harness: p.harnessID,
		At:      p.state.observedAt,
		Subject: identity,
		Evidence: &registry.Report{
			Lifecycle: nil,
			Claim:     nil,
			Activity:  nil,
			Location:  nil,
			Listing:   nil,
			Reporter: registry.Reporter{
				Sequence:     nil,
				Integration:  p.opts.Reporter,
				Version:      p.opts.ReporterVersion,
				MultiSession: p.opts.MultiSession,
			},
			Event:      p.opts.Event,
			Process:    processIdentity(p.harnessID, p.runtime.Processes),
			Attributes: p.attrs,
			Payload:    p.rawPayload,
			Detail:     nil,
		},
	}
	if p.state.lifecycle != "" {
		lifecycle := p.state.lifecycle
		observation.Report().Lifecycle = &lifecycle
	}

	if location := p.runtime.reportLocation(p.harnessID); !location.Empty() {
		observation.SetLocation(&location)
	}

	if p.state.presence != "" {
		presence := p.state.presence
		observation.Report().Claim = &presence
	}

	if p.state.activity != "" {
		activity := p.state.activity
		observation.SetActivity(&activity)
	}

	if observation.Report().Event == "" &&
		(p.state.presence != "" || p.state.activity != "" || p.state.lifecycle != "") {
		observation.Report().Event = "cli"
	}

	return observation
}

func normalizeReportLifecycle(value string) (registry.NativeLifecycle, error) {
	if strings.TrimSpace(value) == "" {
		return "", nil
	}

	lifecycle, err := registry.ParseLifecycle(value)
	if err != nil {
		return "", fmt.Errorf("normalize lifecycle: %w", err)
	}

	return lifecycle, nil
}

func processEvidenceIdentity(
	opts Options,
	processes []processinfo.Process,
) *registry.ProcessIdentity {
	if opts.StartIdentity != "" {
		return &registry.ProcessIdentity{
			Foreground:     false,
			PID:            opts.PID,
			PPID:           opts.PPID,
			ProcessGroupID: opts.ProcessGroupID,
			StartIdentity:  opts.StartIdentity,
			Executable:     opts.Executable,
			CWD:            opts.CWD,
			TTY:            opts.TTY,
		}
	}

	for _, process := range processes {
		if process.PID != opts.PID {
			continue
		}

		return &registry.ProcessIdentity{
			PID:            process.PID,
			PPID:           process.PPID,
			ProcessGroupID: process.ProcessGroupID,
			Foreground:     process.Foreground,
			StartIdentity:  process.StartIdentity,
			Executable:     process.Executable,
			CWD:            process.CWD,
			TTY:            process.TTY,
		}
	}

	return nil
}

func collectLocation(ctx context.Context, noTmux bool) registry.Location {
	for _, driver := range drivers.All() {
		if noTmux && driver.Kind() == registry.MultiplexerTmux {
			continue
		}

		location, err := driver.Current(ctx)
		if err == nil && !location.Empty() {
			return location
		}
	}

	var empty registry.Location

	return empty
}

func processAncestors(ctx context.Context, pid int) []processinfo.Process {
	if pid <= 0 {
		pid = os.Getppid()
	}

	var processes []processinfo.Process

	for range reportProcessAncestorLimit {
		process, found, err := processinfo.Lookup(ctx, pid)
		if err != nil || !found {
			break
		}

		processes = append(processes, process)
		if process.PPID <= 0 || process.PPID == process.PID {
			break
		}

		pid = process.PPID
	}

	return processes
}

func processIdentity(
	harnessID registry.Harness,
	processes []processinfo.Process,
) *registry.ProcessIdentity {
	index, ok := harnessProcessIndex(harnessID, processes)
	if !ok {
		return nil
	}

	selected := processes[index]

	return &registry.ProcessIdentity{
		PID:            selected.PID,
		PPID:           selected.PPID,
		ProcessGroupID: selected.ProcessGroupID,
		Foreground:     selected.Foreground,
		StartIdentity:  selected.StartIdentity,
		Executable:     selected.Executable,
		CWD:            selected.CWD,
		TTY:            selected.TTY,
	}
}

func harnessProcessIndex(harnessID registry.Harness, processes []processinfo.Process) (int, bool) {
	selected := -1

	for index, process := range processes {
		matches := reportProcessMatchesHarness(process, harnessID)
		if selected >= 0 && !matches {
			break
		}

		if matches && (selected < 0 || !adapters.IsWrapper(process)) {
			selected = index
		}
	}

	return selected, selected >= 0
}

func (r Runtime) reportLocation(harnessID registry.Harness) registry.Location {
	paneTTY := r.Location.PaneTTY

	index, ok := harnessProcessIndex(harnessID, r.Processes)
	if !ok || paneTTY == "" || r.Processes[index].TTY == "" ||
		r.Processes[index].TTY == paneTTY {
		return r.Location
	}

	for _, ancestor := range r.Processes[index+1:] {
		if _, isAgent := adapters.ResolveProcess(ancestor); isAgent && ancestor.TTY == paneTTY {
			// An agent in the pane started this one in a terminal of its own, for
			// example to test it. The multiplexer variables are inherited, and the
			// pane shows only the parent agent.
			var empty registry.Location

			return empty
		}
	}

	return r.Location
}

func reportProcessMatchesHarness(process processinfo.Process, expected registry.Harness) bool {
	harnessID, ok := adapters.ResolveProcess(process)

	return ok && harnessID == expected
}

func parentProcessArgs(ctx context.Context) []string {
	process, found, err := processinfo.Lookup(ctx, os.Getppid())
	if err != nil || !found {
		return nil
	}

	return process.Args
}

func (p *reportPreparation) applyPayloadDefaults(d harness.PayloadDefaults) {
	if p.opts.SessionID == "" {
		p.opts.SessionID = d.SessionID
	}

	if p.opts.SessionPath == "" {
		p.opts.SessionPath = d.SessionPath
	}

	if p.opts.Event == "" {
		p.opts.Event = d.Event
	}

	if d.CWD != "" && p.opts.CWDAuto && p.opts.CWD == "" {
		p.opts.CWD = d.CWD
	}

	for key, value := range d.Attributes {
		if _, exists := p.attrs[key]; !exists {
			p.attrs[key] = value
		}
	}
}

func (p *reportPreparation) applyRuntimeDefaults() {
	if p.opts.CWD == "" && p.opts.CWDAuto {
		if wd, err := os.Getwd(); err == nil {
			p.opts.CWD = wd
		}
	}
}

func (p *reportPreparation) resolveProjectRoot(payload harness.PayloadDefaults) string {
	if p.opts.ProjectRoot != "" {
		return p.opts.ProjectRoot
	}

	if root := firstEnv(adapters.EnvNames(p.harnessID, harness.EnvProjectRoot)...); root != "" {
		return root
	}

	if payload.ProjectRoot != "" {
		return payload.ProjectRoot
	}

	if !p.opts.CWDAuto && p.opts.CWD != "" {
		return findProjectRoot(p.opts.CWD)
	}

	if root := findProjectRoot(payload.CWD); root != "" {
		return root
	}

	cwd := p.opts.CWD
	if cwd == "" {
		cwd, _ = os.Getwd()
	}

	return findProjectRoot(cwd)
}

func parseObservedAt(value string) (time.Time, error) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, nil
	}

	t, err := time.Parse(time.RFC3339Nano, value)
	if err != nil {
		return time.Time{}, fmt.Errorf("parsing observed-at: %w", err)
	}

	return t, nil
}

func firstEnv(names ...string) string {
	for _, n := range names {
		if v := strings.TrimSpace(os.Getenv(n)); v != "" {
			return v
		}
	}

	return ""
}

func firstEnvInt(names ...string) int { v := firstEnv(names...); n, _ := strconv.Atoi(v); return n }

func findProjectRoot(start string) string {
	if start == "" {
		return ""
	}

	d, _ := filepath.Abs(start)
	for {
		if _, err := os.Stat(filepath.Join(d, ".git")); err == nil {
			return d
		}

		p := filepath.Dir(d)
		if p == d {
			return ""
		}

		d = p
	}
}

func parseAttributes(values []string) (map[string]string, error) {
	a := map[string]string{}

	for _, v := range values {
		k, x, ok := strings.Cut(v, "=")
		if !ok || strings.TrimSpace(k) == "" {
			return nil, fmt.Errorf("%w: must be key=value: %q", errInvalidAttribute, v)
		}

		a[strings.TrimSpace(k)] = x
	}

	return a, nil
}

func readStdinPayloadData(
	stdin io.Reader, harnessID registry.Harness,
	storeRaw bool, defaultsOnly bool,
) (json.RawMessage, json.RawMessage, error) {
	if !storeRaw && !defaultsOnly {
		return nil, nil, nil
	}

	d, err := readReportPayloadInput(stdin, harnessID)
	if err != nil {
		return nil, nil, fmt.Errorf("read stdin payload: %w", err)
	}

	p, err := normalizeRawPayloadBytes(d)
	if err != nil {
		return nil, nil, fmt.Errorf("encode stdin payload: %w", err)
	}

	if storeRaw {
		return p, p, nil
	}

	return nil, p, nil
}
