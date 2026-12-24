package observer

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"sync"
	"time"

	"github.com/zigai/aht/v2/internal/agentstate"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/processinfo"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/mux/drivers"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	defaultObserverInterval  = time.Second
	idleObserverInterval     = 20 * time.Second
	screenBackoffStartCycles = 4
	screenIdleMaxInterval    = 10 * time.Second
	screenBackoffMaxShift    = 4
	defaultMissingSnapshots  = 2
	// defaultProcessConfirmation is how long a process found only by command
	// name must keep running before it becomes a registry session.
	defaultProcessConfirmation = 3 * time.Second
	// healthWriteInterval bounds how stale the health file may get while the
	// observer status and error category stay unchanged.
	healthWriteInterval        = 30 * time.Second
	initialScreenConfirmations = 2
)

var (
	errObserverContextNil       = errors.New("observer context is nil")
	errDetectionOverrideInvalid = errors.New("agent detection override is invalid")
	errObserverCycleDegraded    = errors.New("observer cycle degraded")
	ErrAlreadyRunning           = errors.New("observer is already running")
)

type ProcessLister func(context.Context) ([]processinfo.Process, error)

type CatalogEntry struct {
	Harness       registry.Harness  `json:"harness"`
	SessionID     string            `json:"session_id,omitempty"`
	SessionPath   string            `json:"session_path,omitempty"`
	ResumeCommand []string          `json:"resume_command,omitempty"`
	CWD           string            `json:"cwd,omitempty"`
	ProjectRoot   string            `json:"project_root,omitempty"`
	ProcessPID    int               `json:"process_pid,omitempty"`
	Current       bool              `json:"current"`
	Activity      registry.Activity `json:"activity,omitempty"`
	Attributes    map[string]string `json:"attributes,omitempty"`
	Title         string            `json:"title,omitempty"`
	Reporter      registry.Reporter `json:"-"`
}
type CatalogLister func(context.Context) ([]CatalogEntry, error)

type Store interface {
	Observe(ctx context.Context, observation registry.Observation) (registry.Session, error)
	ObserveBatch(
		ctx context.Context,
		observations []registry.Observation,
	) ([]registry.Session, error)
	List(ctx context.Context, filter registry.Filter) ([]registry.Session, error)
}

//exhaustruct:optional
type Options struct {
	Store            Store
	StorePath        string
	Interval         time.Duration
	GracePeriod      time.Duration
	ProcessList      ProcessLister
	PaneList         mux.PaneListFunc
	LocationPresence func(context.Context, registry.Location) (registry.Presence, error)
	CatalogList      CatalogLister
	ScreenCapture    mux.ScreenCaptureFunc
	// DisableScreenInspection disables terminal capture and screen-derived state.
	// Native multiplexer activity remains available without reading screen text.
	DisableScreenInspection bool
	DetectionConfigDir      string
	// ProcessConfirmation is how long a continuously running observer waits
	// before recording a process discovered only by its command name. Native
	// reports, current catalog entries, and existing sessions confirm a process
	// at once. Zero uses a 3 second default; a negative value confirms at once.
	// Single-cycle runs confirm at once because they have no history.
	ProcessConfirmation time.Duration
	// ProgramStatusWatch delivers a multiplexer server's panes when a program
	// status changes, so a continuously running observer records it without
	// waiting for a cycle. Nil uses the multiplexer drivers, or nothing when
	// PaneList is set.
	ProgramStatusWatch mux.ProgramStatusWatchFunc
	// IdleInterval is how long a continuously running observer waits after a
	// cycle that changed nothing in a store that reports revisions. Zero uses a
	// 20 second default; a negative value keeps polling at Interval.
	//exhaustruct:optional
	IdleInterval time.Duration
	Now          func() time.Time
	ErrorWriter  io.Writer
	Quiet        bool
}

type Result struct {
	ObservedAt   time.Time `json:"observed_at"`
	Observations int       `json:"observations"`
	Sessions     int       `json:"sessions"`
	Processes    int       `json:"processes"`
	Panes        int       `json:"panes"`
	Catalog      int       `json:"catalog"`
	Present      int       `json:"present"`
	Gone         int       `json:"gone"`
	Changed      int       `json:"changed"`
	Degraded     bool      `json:"degraded"`
	Error        string    `json:"error,omitempty"`
}

type revisionReader interface {
	Revision() uint64
}

type pollSchedule struct {
	source   revisionReader
	revision uint64
	known    bool
}

type processKey struct {
	harness registry.Harness
	pid     int
	start   string
}
type trackedProcess struct {
	process      processinfo.Process
	missingSince time.Time
	missingCount int
}

type paneScreen struct {
	screenDetection

	placements []registry.Observation
	process    processinfo.Process
	harnessID  registry.Harness
}

type screenDetection struct {
	observation registry.Observation
	detected    bool
	polled      bool
	probe       *screenProbe
	err         error
}

type screenProbe struct {
	session   registry.Session
	harnessID registry.Harness
	identity  *registry.ProcessIdentity
	manifest  agentstate.Manifest
	pane      mux.Pane
}

type pendingScreenDecision struct {
	activity      registry.Activity
	ruleID        string
	confirmations uint8
}

type cycleInventory struct {
	processes         []processinfo.Process
	harnessProcesses  []processinfo.Process
	processByPID      map[int]processinfo.Process
	tree              *processTree
	harnessByPID      map[int]registry.Harness
	foregroundTTY     map[string]bool
	knownSessions     []registry.Session
	sessionsByProcess map[processKey]registry.Session
	// panesAt is when the panes were listed. Listing processes can take long,
	// so a program status reading carries this time instead of the cycle start.
	panesAt time.Time
}

type trackedUpdate struct {
	next          map[processKey]trackedProcess
	retired       []processKey
	retiredOffset int
	candidates    map[processKey]time.Time
}

type healthTracker struct {
	path     string
	interval time.Duration
	grace    time.Duration

	//exhaustruct:optional
	mu        sync.Mutex
	startedAt time.Time
	health    Health
	lastWrite time.Time
}

func (h *healthTracker) snapshot() Health {
	h.mu.Lock()
	defer h.mu.Unlock()

	return h.health
}

func (h *healthTracker) record(
	at time.Time,
	degraded bool,
	category string,
	err error,
	result Result,
) error {
	health, shouldWrite := h.update(at, degraded, category, err, result)
	if !shouldWrite || h.path == "" {
		return nil
	}

	if err := h.write(health); err != nil {
		return err
	}

	h.mu.Lock()
	h.lastWrite = at
	h.mu.Unlock()

	return nil
}

func (h *healthTracker) update(
	at time.Time,
	degraded bool,
	category string,
	err error,
	result Result,
) (Health, bool) {
	h.mu.Lock()
	defer h.mu.Unlock()

	wasDegraded := h.health.Degraded

	previousCategory := h.health.LastEnumerationErrorCategory
	if h.startedAt.IsZero() {
		h.startedAt = at
		h.health.PID = os.Getpid()
		h.health.StartedAt = at
		h.health.Interval = h.interval
		h.health.GracePeriod = h.grace
	}

	h.health.LastAttemptAt = at
	h.health.Cycles++
	h.health.Observations += int64(result.Observations)
	h.health.Sessions += int64(result.Sessions)

	h.health.Degraded = degraded
	if err != nil {
		h.health.LastEnumerationErrorCategory = category
		h.health.LastEnumerationError = err.Error()
	} else if !degraded {
		h.health.LastSuccessAt = at
		h.health.LastEnumerationErrorCategory = ""
		h.health.LastEnumerationError = ""
	}

	// Rewrite only on a status or error-category change, or on the slow
	// interval, so steady and persistently degraded cycles do not write.
	shouldWrite := h.lastWrite.IsZero() || at.Sub(h.lastWrite) >= healthWriteInterval ||
		degraded != wasDegraded || h.health.LastEnumerationErrorCategory != previousCategory

	return h.health, shouldWrite
}

func (h *healthTracker) write(health Health) error {
	data, marshalErr := json.MarshalIndent(health, "", "  ")
	if marshalErr != nil {
		return fmt.Errorf("encoding observer health: %w", marshalErr)
	}

	if err := os.MkdirAll(filepath.Dir(h.path), 0o700); err != nil {
		return fmt.Errorf("creating observer health directory: %w", err)
	}

	temp := h.path + ".tmp"
	if err := os.WriteFile(temp, append(data, '\n'), 0o600); err != nil {
		return fmt.Errorf("writing observer health: %w", err)
	}

	if err := os.Rename(temp, h.path); err != nil {
		cleanupErr := os.Remove(temp)
		if cleanupErr != nil && !errors.Is(cleanupErr, os.ErrNotExist) {
			cleanupErr = fmt.Errorf("removing temporary observer health file: %w", cleanupErr)
		} else {
			cleanupErr = nil
		}

		return errors.Join(fmt.Errorf("publishing observer health: %w", err), cleanupErr)
	}

	return nil
}

type pollScheduler struct {
	interval                 time.Duration
	idleInterval             time.Duration
	screenPolled             bool
	screenFingerprints       map[processKey][sha256.Size]byte
	screenStableCycles       int
	lastCycleDegraded        bool
	lastBatchHadRevision     bool
	lastBatchDetailHeartbeat bool
	lastBatchRevisionBefore  uint64
	lastBatchRevisionAfter   uint64
	lastBatchScheduleChanged bool
}

func (p *pollScheduler) nextInterval(
	schedule *pollSchedule,
	cycleErr error,
	pending bool,
) time.Duration {
	if schedule.source == nil || p.idleInterval < 0 {
		p.screenStableCycles = 0

		return p.interval
	}

	revision := schedule.source.Revision()
	sameOrSelfDetail := revision == schedule.revision ||
		p.selfDetailHeartbeatOnly(schedule.revision, revision)
	unchanged := schedule.known && sameOrSelfDetail
	schedule.revision = revision
	schedule.known = true

	if cycleErr != nil || p.lastCycleDegraded || !unchanged || pending {
		p.screenStableCycles = 0

		return p.interval
	}

	if p.screenPolled {
		return p.screenPollInterval()
	}

	return max(p.interval, p.idleInterval)
}

func (p *pollScheduler) selfDetailHeartbeatOnly(
	previousRevision uint64,
	currentRevision uint64,
) bool {
	return p.lastBatchHadRevision &&
		p.lastBatchDetailHeartbeat &&
		!p.lastBatchScheduleChanged &&
		p.lastBatchRevisionBefore == previousRevision &&
		p.lastBatchRevisionAfter == currentRevision &&
		currentRevision == p.lastBatchRevisionBefore+1
}

func (p *pollScheduler) screenPollInterval() time.Duration {
	if p.screenStableCycles < screenBackoffStartCycles {
		return p.interval
	}

	shift := min(p.screenStableCycles-screenBackoffStartCycles+1, screenBackoffMaxShift)
	capInterval := max(p.interval, min(p.idleInterval, screenIdleMaxInterval))

	d := p.interval
	for range shift {
		if d >= capInterval/2 {
			return capInterval
		}

		d *= 2
	}

	return min(d, capInterval)
}

func (p *pollScheduler) recordScreens(
	polled bool,
	fingerprints map[processKey][sha256.Size]byte,
) {
	p.screenPolled = polled
	if len(fingerprints) > 0 && maps.Equal(p.screenFingerprints, fingerprints) {
		p.screenStableCycles++
	} else {
		p.screenStableCycles = 0
	}

	p.screenFingerprints = fingerprints
}

func (p *pollScheduler) beginCycle(degraded bool) {
	p.lastCycleDegraded = degraded
	p.lastBatchHadRevision = false
	p.lastBatchDetailHeartbeat = false
	p.lastBatchScheduleChanged = false
}

func (p *pollScheduler) recordBatchBefore(revision uint64) {
	p.lastBatchRevisionBefore = revision
}

func (p *pollScheduler) recordBatchAfter(
	revision uint64,
	scheduleChanged bool,
	detailHeartbeat bool,
) {
	p.lastBatchRevisionAfter = revision
	p.lastBatchHadRevision = true
	p.lastBatchScheduleChanged = scheduleChanged
	p.lastBatchDetailHeartbeat = detailHeartbeat
}

type Observer struct {
	store                   Store
	grace                   time.Duration
	processList             ProcessLister
	paneList                func(context.Context, []processinfo.Process) ([]mux.Pane, error)
	locationPresence        func(context.Context, registry.Location) (registry.Presence, error)
	catalogList             CatalogLister
	screenCapture           func(context.Context, []mux.Pane) []mux.ScreenCapture
	disableScreenInspection bool
	manifestLoader          agentstate.Loader
	now                     func() time.Time
	errorWriter             io.Writer
	quiet                   bool
	confirmAfter            time.Duration
	statusWatch             mux.ProgramStatusWatchFunc

	//exhaustruct:optional
	lockMu        sync.Mutex
	initialized   bool
	tracked       map[processKey]trackedProcess
	candidates    map[processKey]time.Time
	screenPending map[processKey]pendingScreenDecision
	statusServers map[statusServer]struct{}
	scheduler     pollScheduler
	// statusMu orders program status readings: a cycle holds it from listing
	// panes to recording, and a watch holds it while recording a change.
	//exhaustruct:optional
	statusMu   sync.Mutex
	health     healthTracker
	lockPath   string
	lockFile   *os.File
	running    bool
	continuous bool
}

func New(opts Options) *Observer {
	store, storePath := observerStore(opts)

	processList := opts.ProcessList

	if processList == nil {
		keys := append(drivers.EnvKeys(), processinfo.ChildRoleEnv)
		includeEnv := func(process processinfo.Process) bool {
			_, ok := adapters.ResolveProcess(process)
			return ok
		}
		processList = func(ctx context.Context) ([]processinfo.Process, error) {
			return processinfo.ListWithEnv(ctx, keys, includeEnv)
		}
	}

	paneList := listMultiplexerPanes
	if opts.PaneList != nil {
		paneList = func(ctx context.Context, _ []processinfo.Process) ([]mux.Pane, error) { return opts.PaneList(ctx) }
	}

	checkLocation := opts.LocationPresence
	if checkLocation == nil {
		checkLocation = locationPresence
	}

	now := opts.Now
	if now == nil {
		now = func() time.Time { return time.Now().UTC() }
	}

	interval := opts.Interval
	if interval <= 0 {
		interval = defaultObserverInterval
	}

	errorWriter := opts.ErrorWriter
	if errorWriter == nil {
		errorWriter = os.Stderr
	}

	var healthPath, observerLockPath string
	if storePath != "" {
		healthPath, observerLockPath = HealthPath(storePath), lockPath(storePath)
	}

	catalogList := opts.CatalogList
	if catalogList == nil {
		catalogList = DefaultCatalogList
	}

	screenCapture := captureMultiplexerPanes
	if opts.ScreenCapture != nil {
		screenCapture = captureEachPane(opts.ScreenCapture)
	}

	confirmAfter := opts.ProcessConfirmation
	if confirmAfter == 0 {
		confirmAfter = defaultProcessConfirmation
	}

	idleInterval := opts.IdleInterval
	if idleInterval == 0 {
		idleInterval = idleObserverInterval
	}

	return &Observer{
		store:                   store,
		grace:                   opts.GracePeriod,
		processList:             processList,
		paneList:                paneList,
		locationPresence:        checkLocation,
		catalogList:             catalogList,
		screenCapture:           screenCapture,
		manifestLoader:          agentstate.Loader{ConfigDir: opts.DetectionConfigDir},
		disableScreenInspection: opts.DisableScreenInspection,
		now:                     now,
		errorWriter:             errorWriter,
		quiet:                   opts.Quiet,
		confirmAfter:            confirmAfter,
		statusWatch:             programStatusWatch(opts),
		tracked: make(
			map[processKey]trackedProcess,
		),
		candidates:    make(map[processKey]time.Time),
		screenPending: make(map[processKey]pendingScreenDecision),
		statusServers: make(map[statusServer]struct{}),
		scheduler: pollScheduler{
			interval:                 interval,
			idleInterval:             idleInterval,
			screenPolled:             false,
			screenFingerprints:       nil,
			screenStableCycles:       0,
			lastCycleDegraded:        false,
			lastBatchHadRevision:     false,
			lastBatchDetailHeartbeat: false,
			lastBatchRevisionBefore:  0,
			lastBatchRevisionAfter:   0,
			lastBatchScheduleChanged: false,
		},
		initialized: false,
		health: healthTracker{
			path:      healthPath,
			interval:  interval,
			grace:     opts.GracePeriod,
			startedAt: time.Time{},
			health: Health{
				PID:                          0,
				Interval:                     0,
				GracePeriod:                  0,
				StartedAt:                    time.Time{},
				LastAttemptAt:                time.Time{},
				LastSuccessAt:                time.Time{},
				LastEnumerationErrorCategory: "",
				LastEnumerationError:         "",
				Cycles:                       0,
				Observations:                 0,
				Sessions:                     0,
				Degraded:                     false,
			},
			lastWrite: time.Time{},
		},
		lockPath:   observerLockPath,
		lockFile:   nil,
		running:    false,
		continuous: false,
	}
}

func (o *Observer) Run(ctx context.Context) error {
	return o.run(ctx, nil)
}

// RunWithResults runs the observer and calls handle after every reconciliation
// cycle. It is used by foreground clients that stream cycle results.
func (o *Observer) RunWithResults(ctx context.Context, handle func(Result) error) error {
	return o.run(ctx, handle)
}

func (o *Observer) RunOnce(ctx context.Context) (_ Result, err error) {
	if ctx == nil {
		return Result{}, errObserverContextNil
	}

	if err := o.acquireLock(); err != nil {
		return Result{}, err
	}
	defer func() { err = errors.Join(err, o.releaseLock()) }()

	return o.runCycle(ctx)
}

func (o *Observer) Health() Health {
	return o.health.snapshot()
}

func (o *Observer) nextInterval(schedule *pollSchedule, cycleErr error) time.Duration {
	return o.scheduler.nextInterval(schedule, cycleErr, o.pendingWork())
}

func (o *Observer) pendingWork() bool {
	if len(o.candidates) > 0 || len(o.screenPending) > 0 {
		return true
	}

	for _, process := range o.tracked {
		if process.missingCount > 0 {
			return true
		}
	}

	return false
}

func (o *Observer) run(ctx context.Context, handle func(Result) error) (err error) {
	if ctx == nil {
		return errObserverContextNil
	}

	if err := o.acquireLock(); err != nil {
		return err
	}
	defer func() { err = errors.Join(err, o.releaseLock()) }()

	o.continuous = true
	defer func() { o.continuous = false }()

	var schedule pollSchedule

	schedule.source, _ = o.store.(revisionReader)

	watchCtx, cancelWatchers := context.WithCancel(ctx)
	watchers := newStatusWatchers(o.statusWatch, o.readProgramStatus)

	defer func() {
		cancelWatchers()
		watchers.group.Wait()
	}()

	for {
		result, err := o.runCycle(ctx)
		watchers.sync(watchCtx, o.statusServers)

		if handle != nil {
			if handleErr := handle(result); handleErr != nil {
				return fmt.Errorf("handling observer result: %w", handleErr)
			}
		}

		if err != nil {
			if ctx.Err() != nil {
				return nil
			}

			if !o.quiet && o.errorWriter != nil {
				_, _ = fmt.Fprintf(o.errorWriter, "observer cycle failed: %v\n", err)
			}
		}

		timer := time.NewTimer(o.nextInterval(&schedule, err))
		select {
		case <-ctx.Done():
			timer.Stop()
			return nil
		case <-timer.C:
		}
	}
}

func (o *Observer) runCycle(ctx context.Context) (Result, error) {
	at := o.now().UTC()

	result := Result{
		ObservedAt:   at,
		Observations: 0,
		Sessions:     0,
		Processes:    0,
		Panes:        0,
		Catalog:      0,
		Present:      0,
		Gone:         0,
		Changed:      0,
		Degraded:     false,
		Error:        "",
	}
	if err := o.initializeTracked(ctx); err != nil {
		return o.failCycle(at, "registry", err, "initializing observer state", result)
	}

	processes, err := o.processList(ctx)
	if err != nil {
		return o.failCycle(at, "process-enumeration", err, "listing processes", result)
	}

	result.Processes = len(processes)

	o.statusMu.Lock()
	defer o.statusMu.Unlock()

	panes, paneErr := o.paneList(ctx, processes)
	if paneErr != nil {
		result = result.withDegradation(paneErr)
	}

	panesAt := o.now().UTC()

	result.Panes = len(panes)
	sortPanesByPriority(panes)

	catalogEntries, catalogErr := o.catalogList(ctx)
	if catalogErr != nil {
		result = result.withDegradation(catalogErr)
	}

	result.Catalog = len(catalogEntries)

	knownSessions, sessionErr := o.store.List(ctx, registry.Filter{})
	if sessionErr != nil {
		return o.failCycle(
			at,
			"registry",
			sessionErr,
			"listing sessions for state detection",
			result,
		)
	}

	processByPID := processesByPID(processes)
	tree := newProcessTree(processByPID)
	sessionsByProcess := indexSessionsByProcess(knownSessions)
	catalogEntries, catalogByPID := claimCurrentCatalogEntries(catalogEntries, processByPID)
	harnessByPID := resolveHarnesses(processes)
	pruneNestedHarnesses(processes, tree, harnessByPID, sessionsByProcess)
	processes = normalizeHarnessForeground(processes, tree, harnessByPID)
	catalogEntries, catalogByPID = augmentProcessCatalogEntries(
		processes,
		harnessByPID,
		sessionsByProcess,
		catalogEntries,
		catalogByPID,
	)

	candidates := o.holdUnconfirmedProcesses(
		sessionsByProcess,
		catalogByPID,
		processByPID,
		harnessByPID,
		at,
	)

	harnessProcesses := filterHarnessProcesses(processes, harnessByPID)
	observations := make(
		[]registry.Observation,
		0,
		len(harnessProcesses)*2+len(catalogEntries),
	)

	inventory := cycleInventory{
		processes:         processes,
		harnessProcesses:  harnessProcesses,
		processByPID:      processByPID,
		tree:              tree,
		harnessByPID:      harnessByPID,
		foregroundTTY:     indexForegroundTTYs(processes),
		knownSessions:     knownSessions,
		sessionsByProcess: sessionsByProcess,
		panesAt:           panesAt,
	}

	sightings, current := processSightings(inventory, catalogByPID, at)
	observations = append(observations, sightings...)
	result.Present += len(sightings)

	placements, locationPIDs, detectErr := o.paneObservations(ctx, inventory, panes, at)
	observations = append(observations, placements...)

	if detectErr != nil {
		result = result.withDegradation(detectErr)
	}

	if paneErr == nil {
		observations = append(
			observations,
			observationsForUnlocatedProcesses(
				o.manifestLoader,
				inventory,
				locationPIDs,
				at,
				!o.disableScreenInspection,
			)...,
		)
	}

	observations = append(observations, catalogObservations(catalogEntries, processByPID, at)...)

	gone, update := o.retireMissingProcesses(current, at)
	update.candidates = candidates
	update.retiredOffset = len(observations)

	observations = append(observations, gone...)
	result.Gone += len(gone)

	reconciled, reconcileErr := o.reconcileUnobservedSessions(ctx, knownSessions, processByPID, at)

	observations = append(observations, reconciled...)
	result.Gone += goneVerificationCount(reconciled)

	if reconcileErr != nil {
		result = result.withDegradation(reconcileErr)
	}

	o.prunePendingScreenDecisions(current)

	return o.recordObservations(ctx, at, knownSessions, observations, update, result)
}

func (o *Observer) paneObservations(
	ctx context.Context,
	inventory cycleInventory,
	panes []mux.Pane,
	at time.Time,
) ([]registry.Observation, map[int]bool, error) {
	locationPIDs := make(map[int]bool, len(inventory.harnessProcesses))
	screens := o.paneScreens(inventory, panes, locationPIDs, at)

	var probed []mux.Pane

	for _, screen := range screens {
		if screen.probe != nil {
			probed = append(probed, screen.probe.pane)
		}
	}

	captures := o.screenCapture(ctx, probed)
	observations := make([]registry.Observation, 0, len(panes))

	var detectErr error

	screenPolled := false

	var nextFingerprints map[processKey][sha256.Size]byte

	for _, screen := range screens {
		observations = append(observations, screen.placements...)

		polled := screen.polled
		probe := screen.probe

		var capture mux.ScreenCapture

		if probe != nil {
			capture = captures[0]
			screen.screenDetection = o.screenState(*probe, capture, at)
			captures = captures[1:]
		}

		if polled {
			screenPolled = true

			if nextFingerprints == nil {
				nextFingerprints = make(map[processKey][sha256.Size]byte)
			}

			key := processKey{
				harness: screen.harnessID,
				pid:     screen.process.PID,
				start:   screen.process.StartIdentity,
			}
			nextFingerprints[key] = screenFingerprint(
				probe != nil,
				screen.observation.Reading(),
				capture,
			)
		}

		if screen.detected && o.screenDecisionReady(
			inventory.sessionsByProcess,
			screen.harnessID,
			screen.process,
			screen.observation,
		) {
			observations = append(observations, screen.observation)
		}

		detectErr = errors.Join(detectErr, screen.err)
	}

	o.scheduler.recordScreens(screenPolled, nextFingerprints)

	return observations, locationPIDs, detectErr
}

func screenFingerprint(
	hasProbe bool,
	screenObs *registry.ScreenObservation,
	capture mux.ScreenCapture,
) [sha256.Size]byte {
	h := sha256.New()

	if hasProbe {
		if capture.Err != nil {
			_, _ = h.Write([]byte("err:"))
			_, _ = h.Write([]byte(capture.Err.Error()))
		} else {
			_, _ = h.Write([]byte("cap:"))
			_, _ = h.Write([]byte(capture.Snapshot.Title))
			_, _ = h.Write([]byte{0})
			_, _ = h.Write([]byte(capture.Snapshot.Text))
		}
	} else if screenObs != nil {
		_, _ = h.Write([]byte("act:"))
		_, _ = h.Write([]byte(screenObs.Activity))
		_, _ = h.Write([]byte{0})
		_, _ = h.Write([]byte(screenObs.Reason))
	}

	var sum [sha256.Size]byte
	h.Sum(sum[:0])

	return sum
}

func (o *Observer) paneScreens(
	inventory cycleInventory,
	panes []mux.Pane,
	locationPIDs map[int]bool,
	at time.Time,
) []paneScreen {
	screens := make([]paneScreen, len(panes))
	paneCommandCounts := commandPaneCounts(panes)

	clear(o.statusServers)

	for i, pane := range panes {
		process, harnessID, ok := multiplexerPaneProcess(
			pane,
			inventory.harnessProcesses,
			inventory.tree,
			inventory.harnessByPID,
			paneCommandCounts,
		)

		claimed := locationPIDs[process.PID]
		screens[i].placements = panePlacementObservations(
			inventory,
			pane,
			process,
			ok,
			locationPIDs,
			at,
		)

		if ok {
			o.statusServers[statusServer{kind: pane.Location.Kind, id: pane.Location.ServerID}] = struct{}{}
		}

		if !ok || claimed ||
			nestedHarnessProcess(process, inventory.tree, inventory.harnessByPID) {
			continue
		}

		// Only infer a foreground owner when controlling-TTY job-control metadata is unavailable.
		if !o.foregroundCandidate(pane, process, inventory.foregroundTTY) {
			continue
		}

		screens[i].process, screens[i].harnessID = process, harnessID
		screens[i].screenDetection = o.detectScreenState(
			inventory,
			harnessID,
			process,
			pane,
			at,
		)
	}

	return screens
}

func (o *Observer) retireMissingProcesses(
	current map[processKey]trackedProcess,
	at time.Time,
) ([]registry.Observation, trackedUpdate) {
	if len(o.tracked) == 0 {
		return nil, trackedUpdate{
			next:          current,
			retired:       nil,
			retiredOffset: 0,
			candidates:    nil,
		}
	}

	var (
		observations []registry.Observation
		next         map[processKey]trackedProcess
		retired      []processKey
	)

	for key, old := range o.tracked {
		if _, ok := current[key]; ok {
			continue
		}

		if next == nil {
			next = make(map[processKey]trackedProcess, len(current)+len(o.tracked))
			maps.Copy(next, current)
		}

		old.missingCount++
		if old.missingSince.IsZero() {
			old.missingSince = at
		}

		next[key] = old

		if !o.missingProcessRetired(old, at) {
			continue
		}

		observations = append(
			observations,
			processObservation(key.harness, at, &registry.Sighting{
				Process: *processIdentity(old.process),
				Present: false,
			}),
		)
		retired = append(retired, key)
	}

	if next == nil {
		next = current
	}

	return observations, trackedUpdate{
		next:          next,
		retired:       retired,
		retiredOffset: 0,
		candidates:    nil,
	}
}

func (o *Observer) missingProcessRetired(process trackedProcess, at time.Time) bool {
	if o.grace == 0 {
		return process.missingCount >= defaultMissingSnapshots
	}

	return o.grace > 0 && at.Sub(process.missingSince) >= o.grace
}

func (o *Observer) recordObservations(
	ctx context.Context,
	at time.Time,
	knownSessions []registry.Session,
	observations []registry.Observation,
	update trackedUpdate,
	result Result,
) (Result, error) {
	result.Observations = len(observations)
	o.scheduler.beginCycle(result.Degraded)

	var recorded []bool

	if len(observations) > 0 {
		var observeErr error

		result, recorded, observeErr = o.recordObservationBatch(
			ctx,
			knownSessions,
			observations,
			result,
		)
		if observeErr != nil {
			if errors.Is(observeErr, registry.ErrObservationConflict) {
				o.applyTrackedUpdate(update, recorded)
			}

			return o.failCycle(at, "registry", observeErr, "recording observations", result)
		}
	}

	o.applyTrackedUpdate(update, recorded)

	if err := o.recordCycleHealth(at, result); err != nil {
		result = result.withDegradation(err)
		o.scheduler.lastCycleDegraded = result.Degraded

		return result, fmt.Errorf("recording observer health: %w", err)
	}

	return result, nil
}

func (o *Observer) recordObservationBatch(
	ctx context.Context,
	knownSessions []registry.Session,
	observations []registry.Observation,
	result Result,
) (Result, []bool, error) {
	revReader, hasRev := o.store.(revisionReader)
	if hasRev {
		o.scheduler.recordBatchBefore(revReader.Revision())
	}

	sessions, recorded, observeErr := o.observeBatch(ctx, observations)
	result.Sessions = len(sessions)
	result.Changed = len(sessions)

	if observeErr != nil {
		o.scheduler.lastBatchScheduleChanged = true

		return result, recorded, observeErr
	}

	if hasRev {
		scheduleChanged, detailHeartbeat := sessionsScheduleDelta(knownSessions, sessions)
		o.scheduler.recordBatchAfter(revReader.Revision(), scheduleChanged, detailHeartbeat)
	}

	return result, recorded, nil
}

func sessionsScheduleDelta(before []registry.Session, after []registry.Session) (bool, bool) {
	if len(after) == 0 {
		return false, false
	}

	beforeByID := make(map[string]registry.Session, len(before))
	for _, session := range before {
		beforeByID[session.ID] = session
	}

	detailHeartbeat := false

	for _, session := range after {
		prev, ok := beforeByID[session.ID]
		if !ok || !sessionScheduleEqual(prev, session) {
			return true, false
		}

		if prev.Detail != nil && session.Detail != nil &&
			!prev.Detail.ObservedAt.Equal(session.Detail.ObservedAt) {
			detailHeartbeat = true
		}
	}

	return false, detailHeartbeat
}

func sessionScheduleEqual(left registry.Session, right registry.Session) bool {
	return sessionIdentityScheduleEqual(left, right) &&
		sessionTimestampsScheduleEqual(left, right) &&
		sessionExtrasScheduleEqual(left, right) &&
		livenessScheduleEqual(left, right)
}

func sessionIdentityScheduleEqual(left registry.Session, right registry.Session) bool {
	return left.ID == right.ID &&
		left.Harness == right.Harness &&
		left.IdentityState == right.IdentityState &&
		left.SessionID == right.SessionID &&
		left.SessionPath == right.SessionPath &&
		left.CWD == right.CWD &&
		left.ProjectRoot == right.ProjectRoot &&
		left.Location == right.Location
}

func sessionTimestampsScheduleEqual(left registry.Session, right registry.Session) bool {
	return left.CreatedAt.Equal(right.CreatedAt) &&
		left.PresenceChangedAt.Equal(right.PresenceChangedAt) &&
		left.ActivityChangedAt.Equal(right.ActivityChangedAt)
}

func sessionExtrasScheduleEqual(left registry.Session, right registry.Session) bool {
	return (left.ResumeCommand == nil) == (right.ResumeCommand == nil) &&
		slices.Equal(left.ResumeCommand, right.ResumeCommand) &&
		processEqual(left.Process, right.Process) &&
		detailScheduleEqual(left.Detail, right.Detail)
}

func processEqual(left *registry.ProcessIdentity, right *registry.ProcessIdentity) bool {
	if left == nil || right == nil {
		return left == right
	}

	return *left == *right
}

func detailScheduleEqual(left *registry.StateDetail, right *registry.StateDetail) bool {
	if left == nil || right == nil {
		return left == right
	}

	return left.Value == right.Value &&
		left.Quality == right.Quality &&
		left.Authority == right.Authority
}

func livenessScheduleEqual(left registry.Session, right registry.Session) bool {
	if left.Presence() != right.Presence() {
		return false
	}

	leftAct, rightAct := left.Activity(), right.Activity()
	if (leftAct == nil) != (rightAct == nil) {
		return false
	}

	if leftAct != nil && *leftAct != *rightAct {
		return false
	}

	return decisionScheduleEqual(left.Decision(), right.Decision())
}

func decisionScheduleEqual(left *registry.ActivityDecision, right *registry.ActivityDecision) bool {
	if left == nil || right == nil {
		return left == right
	}

	return left.Authority == right.Authority &&
		left.Reason == right.Reason &&
		left.RuleID == right.RuleID &&
		left.ManifestSource == right.ManifestSource &&
		left.ManifestVersion == right.ManifestVersion &&
		left.FallbackReason == right.FallbackReason &&
		left.Process == right.Process
}

func (o *Observer) applyTrackedUpdate(update trackedUpdate, recorded []bool) {
	for index, key := range update.retired {
		if recorded[update.retiredOffset+index] {
			delete(update.next, key)
		}
	}

	o.tracked = update.next
	o.candidates = update.candidates
}

func (o *Observer) failCycle(
	at time.Time,
	component string,
	err error,
	wrapMsg string,
	result Result,
) (Result, error) {
	result = result.withDegradation(err)
	healthErr := o.health.record(at, true, component, err, result)

	return result, joinObserverHealthError(fmt.Errorf("%s: %w", wrapMsg, err), healthErr)
}

func (o *Observer) recordCycleHealth(at time.Time, result Result) error {
	if result.Degraded {
		return o.health.record(
			at,
			true,
			"reconciliation",
			fmt.Errorf("%w: %s", errObserverCycleDegraded, result.Error),
			result,
		)
	}

	return o.health.record(at, false, "", nil, result)
}

func observerStore(opts Options) (Store, string) {
	if opts.Store != nil {
		return opts.Store, opts.StorePath
	}

	storePath := opts.StorePath
	if storePath == "" {
		storePath = registry.DefaultStorePath()
	}

	return registry.NewJournal(storePath, adapters.Rules{}), storePath
}

// An agent can itself look like a wrapper (pi runs as node), so only a chain of
// wrappers counts as launching the descendant; agents nested behind other tools
// belong to the outer agent.
func launchesHarnessThroughWrappers(
	wrapperPID int,
	harnessID registry.Harness,
	processes []processinfo.Process,
	tree *processTree,
	harnessByPID map[int]registry.Harness,
) bool {
	for _, process := range processes {
		if process.PID == wrapperPID || harnessByPID[process.PID] != harnessID {
			continue
		}

		for ppid := range tree.parents(process.PID) {
			if ppid == wrapperPID {
				return true
			}

			parent, ok := tree.byPID[ppid]
			if !ok || !adapters.IsWrapper(parent) {
				break
			}
		}
	}

	return false
}

func joinObserverHealthError(primary error, healthErr error) error {
	if healthErr == nil {
		return primary
	}

	return errors.Join(primary, fmt.Errorf("recording observer health: %w", healthErr))
}

func sortPanesByPriority(panes []mux.Pane) {
	slices.SortStableFunc(panes, func(left, right mux.Pane) int {
		return cmp.Compare(
			drivers.Precedence(right.Location.Kind),
			drivers.Precedence(left.Location.Kind),
		)
	})
}

func processesByPID(processes []processinfo.Process) map[int]processinfo.Process {
	processByPID := make(map[int]processinfo.Process, len(processes))
	for _, process := range processes {
		if process.PID > 0 {
			processByPID[process.PID] = process
		}
	}

	return processByPID
}

func claimCurrentCatalogEntries(
	entries []CatalogEntry,
	processByPID map[int]processinfo.Process,
) ([]CatalogEntry, map[int]CatalogEntry) {
	catalogByPID := make(map[int]CatalogEntry)

	entries = slices.Clone(entries)
	for index, entry := range entries {
		if !entry.Current || entry.ProcessPID <= 0 {
			continue
		}

		if _, ok := catalogListedProcess(entry, processByPID); !ok {
			// Keep the saved catalog identity and metadata, but not a stale PID claim.
			entries[index].Current = false
			entries[index].ProcessPID = 0

			continue
		}

		catalogByPID[entry.ProcessPID] = entry
	}

	return entries, catalogByPID
}

func filterHarnessProcesses(
	processes []processinfo.Process,
	harnessByPID map[int]registry.Harness,
) []processinfo.Process {
	if len(harnessByPID) == 0 {
		return nil
	}

	filtered := make([]processinfo.Process, 0, len(harnessByPID))
	for _, process := range processes {
		if _, ok := harnessByPID[process.PID]; ok {
			filtered = append(filtered, process)
		}
	}

	return filtered
}

func indexForegroundTTYs(processes []processinfo.Process) map[string]bool {
	known := make(map[string]bool)

	for _, process := range processes {
		if process.TTY != "" && (process.Foreground || process.ProcessGroupID > 0) {
			known[process.TTY] = true
		}
	}

	return known
}

func indexSessionsByProcess(sessions []registry.Session) map[processKey]registry.Session {
	if len(sessions) == 0 {
		return nil
	}

	byProcess := make(map[processKey]registry.Session, len(sessions))
	for _, session := range sessions {
		if session.Process == nil {
			continue
		}

		key := processKey{
			harness: session.Harness,
			pid:     session.Process.PID,
			start:   session.Process.StartIdentity,
		}
		if _, exists := byProcess[key]; !exists {
			byProcess[key] = session
		}
	}

	return byProcess
}

func augmentProcessCatalogEntries(
	processes []processinfo.Process,
	harnessByPID map[int]registry.Harness,
	sessionsByProcess map[processKey]registry.Session,
	entries []CatalogEntry,
	catalogByPID map[int]CatalogEntry,
) ([]CatalogEntry, map[int]CatalogEntry) {
	for _, process := range processes {
		harnessID, ok := harnessByPID[process.PID]
		if !ok {
			continue
		}

		if _, exists := catalogByPID[process.PID]; exists {
			continue
		}

		if reportedSessionOwns(sessionsByProcess, harnessID, process) {
			continue
		}

		identity, ok := adapters.ProcessSessionIdentity(harnessID, process)
		if !ok || (identity.SessionID == "" && identity.SessionPath == "") {
			continue
		}

		entry := CatalogEntry{
			Harness:     harnessID,
			SessionID:   identity.SessionID,
			SessionPath: identity.SessionPath,
			ResumeCommand: adapters.ResumeCommandFor(
				harnessID,
				identity.SessionID,
				identity.SessionPath,
			),
			CWD:         cmp.Or(identity.CWD, process.CWD),
			ProjectRoot: "",
			ProcessPID:  process.PID,
			Current:     true,
			Activity:    "",
			Attributes:  identity.Attributes,
			Title:       "",
			Reporter: registry.Reporter{
				Sequence:     nil,
				Integration:  "",
				Version:      0,
				MultiSession: false,
			},
		}
		entries = append(entries, entry)
		catalogByPID[process.PID] = entry
	}

	return entries, catalogByPID
}

func resolveHarnesses(processes []processinfo.Process) map[int]registry.Harness {
	harnessByPID := make(map[int]registry.Harness)

	for _, process := range processes {
		if process.PID <= 0 || process.StartIdentity == "" {
			continue
		}

		harnessID, ok := resolveHarness(process)
		if !ok {
			continue
		}

		harnessByPID[process.PID] = harnessID
	}

	return harnessByPID
}

func pruneNestedHarnesses(
	processes []processinfo.Process,
	tree *processTree,
	harnessByPID map[int]registry.Harness,
	sessionsByProcess map[processKey]registry.Session,
) {
	if len(harnessByPID) <= 1 {
		return
	}

	candidates := filterHarnessProcesses(processes, harnessByPID)
	for _, process := range candidates {
		harnessID, ok := harnessByPID[process.PID]
		if !ok || !adapters.IsWrapper(process) {
			continue
		}

		if launchesHarnessThroughWrappers(
			process.PID,
			harnessID,
			candidates,
			tree,
			harnessByPID,
		) {
			delete(harnessByPID, process.PID)
		}
	}

	for _, process := range candidates {
		harnessID, ok := harnessByPID[process.PID]
		if !ok {
			continue
		}

		// A native report attaches to the innermost agent of a nested chain,
		// so the inner process stays tracked once a reported session owns it.
		if hasAncestorHarness(process.PID, harnessID, tree, harnessByPID) &&
			!reportedSessionOwns(sessionsByProcess, harnessID, process) {
			delete(harnessByPID, process.PID)
		}
	}
}

func reportedSessionOwns(
	sessionsByProcess map[processKey]registry.Session,
	harnessID registry.Harness,
	process processinfo.Process,
) bool {
	session, ok := sessionsByProcess[processKey{
		harness: harnessID,
		pid:     process.PID,
		start:   process.StartIdentity,
	}]

	return ok &&
		session.Presence() == registry.PresenceLive &&
		(session.SessionID != "" || session.SessionPath != "")
}

func processSightings(
	inventory cycleInventory,
	catalogByPID map[int]CatalogEntry,
	at time.Time,
) ([]registry.Observation, map[processKey]trackedProcess) {
	observations := make([]registry.Observation, 0, len(inventory.harnessProcesses))
	current := make(map[processKey]trackedProcess, len(inventory.harnessProcesses))

	for _, process := range inventory.harnessProcesses {
		harnessID := inventory.harnessByPID[process.PID]

		key := processKey{harness: harnessID, pid: process.PID, start: process.StartIdentity}
		current[key] = trackedProcess{process: process, missingSince: time.Time{}, missingCount: 0}

		var identity registry.ObservationIdentity

		if entry, ok := catalogByPID[process.PID]; ok && entry.Harness == harnessID {
			identity = registry.ObservationIdentity{
				SessionID:   entry.SessionID,
				SessionPath: entry.SessionPath,
				CWD:         entry.CWD,
				Attributes:  nil,
			}
		}

		observations = append(
			observations,
			registry.Observation{
				Harness:  harnessID,
				At:       at,
				Subject:  identity,
				Evidence: &registry.Sighting{Process: *processIdentity(process), Present: true},
			},
		)
	}

	return observations, current
}

func paneLocation(pane mux.Pane) registry.Location {
	location := pane.Location
	if location.PanePID == 0 && len(pane.Processes) > 0 {
		location.PanePID = pane.Processes[0].PID
	}

	if location.PaneTTY == "" {
		location.PaneTTY = pane.ProcessTTY
	}

	return location
}

func catalogObservations(
	entries []CatalogEntry,
	processByPID map[int]processinfo.Process,
	at time.Time,
) []registry.Observation {
	observations := make([]registry.Observation, 0, len(entries))

	for _, entry := range entries {
		if entry.Harness == "" || entry.SessionID == "" {
			continue
		}

		identity := registry.ObservationIdentity{
			SessionID: entry.SessionID, SessionPath: entry.SessionPath, CWD: entry.CWD,
			Attributes: cloneAttributes(entry.Attributes),
		}
		metadata := &registry.Listing{
			ResumeCommand: append([]string(nil), entry.ResumeCommand...),
			CWD:           entry.CWD,
			ProjectRoot:   entry.ProjectRoot,
			ProcessPID:    entry.ProcessPID,
			Current:       entry.Current,
		}

		if entry.Current {
			if process, ok := catalogListedProcess(entry, processByPID); ok {
				metadata.ProcessStartIdentity = process.StartIdentity
			}
		}

		observations = append(
			observations,
			registry.Observation{
				Harness:  entry.Harness,
				At:       at,
				Subject:  identity,
				Evidence: metadata,
			},
		)
		if report, ok := catalogActivityReport(entry, processByPID); ok {
			observations = append(observations, adapters.PrepareObservation(registry.Observation{
				Harness: entry.Harness, At: at, Subject: identity, Evidence: report,
			}))
		}
	}

	return observations
}

func goneVerificationCount(observations []registry.Observation) int {
	count := 0

	for _, observation := range observations {
		if verification, ok := observation.Evidence.(*registry.Verification); !ok ||
			verification.Presence == registry.PresenceGone {
			count++
		}
	}

	return count
}

// holdUnconfirmedProcesses removes processes matched only by command name from
// this cycle until they are confirmed, so short-lived commands that share a
// harness executable name never become registry sessions.
func (o *Observer) holdUnconfirmedProcesses(
	sessionsByProcess map[processKey]registry.Session,
	catalogByPID map[int]CatalogEntry,
	processByPID map[int]processinfo.Process,
	harnessByPID map[int]registry.Harness,
	at time.Time,
) map[processKey]time.Time {
	var pending map[processKey]time.Time

	for pid, harnessID := range harnessByPID {
		key := processKey{harness: harnessID, pid: pid, start: processByPID[pid].StartIdentity}
		if o.processConfirmed(key, sessionsByProcess, catalogByPID, at) {
			continue
		}

		firstSeen, ok := o.candidates[key]
		if !ok {
			firstSeen = at
		}

		if pending == nil {
			pending = make(map[processKey]time.Time)
		}

		pending[key] = firstSeen

		delete(harnessByPID, pid)
	}

	return pending
}

// processConfirmed reports whether a harness process may create or update a
// registry session. A process is confirmed by an existing session for the same
// process (native reports create one), by a current catalog entry, by earlier
// tracking, or by running for the confirmation period.
func (o *Observer) processConfirmed(
	key processKey,
	sessionsByProcess map[processKey]registry.Session,
	catalogByPID map[int]CatalogEntry,
	at time.Time,
) bool {
	if !o.continuous || o.confirmAfter < 0 {
		return true
	}

	if _, ok := o.tracked[key]; ok {
		return true
	}

	if entry, ok := catalogByPID[key.pid]; ok && entry.Harness == key.harness {
		return true
	}

	if _, ok := sessionsByProcess[key]; ok {
		return true
	}

	firstSeen, ok := o.candidates[key]

	return ok && at.Sub(firstSeen) >= o.confirmAfter
}

func resolveHarness(process processinfo.Process) (registry.Harness, bool) {
	harnessID, ok := adapters.ResolveProcess(process)
	if !ok {
		return "", false
	}

	return observableHarness(process, harnessID)
}

func observableHarness(
	process processinfo.Process,
	harnessID registry.Harness,
) (registry.Harness, bool) {
	if process.Env[processinfo.ChildRoleEnv] != "" || process.PID == os.Getpid() ||
		isReportCommand(process.Args, harnessID) {
		return "", false
	}

	if filter, ok := adapters.ProcessFilterFor(harnessID); ok {
		if !filter.ObservableProcess(process) {
			return "", false
		}
	}

	return harnessID, true
}

func isReportCommand(args []string, harnessID registry.Harness) bool {
	for i, arg := range args {
		if arg == "report" && slices.Contains(args[i+1:], string(harnessID)) {
			return true
		}
	}

	return false
}

func hasAncestorHarness(
	pid int,
	harnessID registry.Harness,
	tree *processTree,
	harnessByPID map[int]registry.Harness,
) bool {
	for parent := range tree.parents(pid) {
		if harnessByPID[parent] == harnessID {
			return true
		}
	}

	return false
}

func observationsForUnlocatedProcesses(
	manifestLoader agentstate.Loader,
	inventory cycleInventory,
	locationPIDs map[int]bool,
	at time.Time,
	inspectScreen bool,
) []registry.Observation {
	observations := make([]registry.Observation, 0, len(inventory.harnessByPID))
	for pid, harnessID := range inventory.harnessByPID {
		if locationPIDs[pid] {
			continue
		}
		// harnessByPID is a filtered subset of processByPID from the same cycle snapshot.
		process := inventory.processByPID[pid]
		identity := processIdentity(process)

		var emptyLocation registry.Location

		observations = append(
			observations,
			processObservation(harnessID, at, &registry.Placement{
				Process:  *identity,
				Location: emptyLocation,
			}),
		)

		session := sessionForProcessMap(inventory.sessionsByProcess, harnessID, identity)
		if cleared, ok := clearedProgramStatusReading(session, identity, inventory.panesAt); ok {
			observations = append(observations, cleared)

			continue
		}

		if !inspectScreen {
			continue
		}

		if screenObservation, detected := unavailableScreenState(
			manifestLoader,
			inventory.sessionsByProcess,
			harnessID,
			process,
			at,
			"screen_not_in_supported_multiplexer",
		); detected {
			observations = append(observations, screenObservation)
		}
	}

	return observations
}

func unobservedSessionAbsence(
	session registry.Session,
	processByPID map[int]processinfo.Process,
	at time.Time,
) (registry.Observation, bool) {
	var empty registry.Observation

	if session.Process != nil && session.Process.Complete() {
		if process, ok := processByPID[session.Process.PID]; ok &&
			(process.StartIdentity == "" || process.StartIdentity == session.Process.StartIdentity) {
			return empty, false
		}

		present := false

		return processObservation(
			session.Harness,
			at,
			&registry.Sighting{Process: registry.ProcessIdentity{
				PPID: 0, ProcessGroupID: 0, Foreground: false, Executable: "", CWD: "", TTY: "",
				PID:           session.Process.PID,
				StartIdentity: session.Process.StartIdentity,
			}, Present: present},
		), true
	}

	panePID := session.Location.PanePID
	if session.Process == nil && panePID > 0 {
		if _, ok := processByPID[panePID]; ok {
			return empty, false
		}

		present := false

		identity := registry.ObservationIdentity{
			SessionID: session.SessionID, SessionPath: session.SessionPath, CWD: session.CWD,
			Attributes: nil,
		}
		if native := session.Observations.Native; native != nil {
			identity.Attributes = native.Attributes
		}

		return registry.Observation{
			Harness: session.Harness,
			At:      at,
			Subject: identity,
			Evidence: &registry.Sighting{
				Process: registry.ProcessIdentity{
					PID:            0,
					PPID:           0,
					ProcessGroupID: 0,
					Foreground:     false,
					StartIdentity:  "",
					Executable:     "",
					CWD:            "",
					TTY:            "",
				},
				Present: present,
			},
		}, true
	}

	return empty, false
}

func sessionForProcessMap(
	sessions map[processKey]registry.Session,
	harnessID registry.Harness,
	identity *registry.ProcessIdentity,
) registry.Session {
	if found, ok := sessions[processKey{
		harness: harnessID,
		pid:     identity.PID,
		start:   identity.StartIdentity,
	}]; ok {
		return found
	}

	var session registry.Session

	session.Harness = harnessID
	session.Process = identity

	return session
}

func screenFallbackMetadata(
	session registry.Session,
	harnessID registry.Harness,
	at time.Time,
) (string, string) {
	policy := (adapters.Rules{}).Policy(harnessID)
	if policy.Authority != registry.AuthorityHook {
		return "", ""
	}

	return policy.Reporter, registry.EvaluateHook(session, policy, at).Reason
}

func unavailableScreenState(
	manifestLoader agentstate.Loader,
	sessions map[processKey]registry.Session,
	harnessID registry.Harness,
	process processinfo.Process,
	at time.Time,
	reason string,
) (registry.Observation, bool) {
	if !manifestLoader.Supports(harnessID) {
		var empty registry.Observation
		return empty, false
	}

	identity := processIdentity(process)

	session := sessionForProcessMap(sessions, harnessID, identity)
	if !shouldDetectScreen(session, at) {
		var empty registry.Observation
		return empty, false
	}

	observation := screenObservation(session, harnessID, identity, at, at, agentstate.Decision{
		Activity:        registry.ActivityUnknown,
		Detail:          "",
		Reason:          reason,
		RuleID:          "",
		ManifestSource:  "",
		ManifestVersion: 0,
		Warning:         "",
		Evidence:        nil,
	})

	return observation, true
}

func (o *Observer) detectScreenState(
	inventory cycleInventory,
	harnessID registry.Harness,
	process processinfo.Process,
	pane mux.Pane,
	at time.Time,
) screenDetection {
	var detection screenDetection

	identity := processIdentity(process)
	session := sessionForProcessMap(inventory.sessionsByProcess, harnessID, identity)

	observation, changed, tracked := programStatusReading(
		session,
		identity,
		pane,
		inventory.panesAt,
	)
	if tracked {
		detection.observation, detection.detected = observation, changed

		return detection
	}

	if !o.manifestLoader.Supports(harnessID) || !shouldDetectScreen(session, at) {
		return detection
	}

	if pane.Activity != nil {
		reason := pane.StateReason
		if reason == "" {
			reason = "multiplexer_agent_status"
		}

		detection.detected, detection.polled = true, true
		detection.observation = screenObservation(
			session,
			harnessID,
			identity,
			at,
			at,
			agentstate.Decision{
				Activity:        *pane.Activity,
				Detail:          "",
				Reason:          reason,
				RuleID:          "",
				ManifestSource:  "",
				ManifestVersion: 0,
				Warning:         "",
				Evidence:        nil,
			},
		)

		return detection
	}

	if o.disableScreenInspection {
		return detection
	}

	manifest, err := o.manifestLoader.Load(harnessID)
	if err != nil {
		detection.err = fmt.Errorf("loading %s detection manifest: %w", harnessID, err)

		return detection
	}

	detection.polled = true
	detection.probe = &screenProbe{
		session:   session,
		harnessID: harnessID,
		identity:  identity,
		manifest:  manifest,
		pane:      pane,
	}

	return detection
}

func (o *Observer) screenDecisionReady(
	sessions map[processKey]registry.Session,
	harnessID registry.Harness,
	process processinfo.Process,
	observation registry.Observation,
) bool {
	if !o.continuous ||
		observation.Reading() == nil ||
		observation.ActivityClaim() == nil ||
		observation.Reading().Authority != registry.AuthorityScreen {
		return true
	}

	identity := processIdentity(process)

	session := sessionForProcessMap(sessions, harnessID, identity)
	if screenObservationMatches(session, identity, observation) {
		delete(o.screenPending, processKey{
			harness: harnessID,
			pid:     process.PID,
			start:   process.StartIdentity,
		})

		return true
	}

	key := processKey{harness: harnessID, pid: process.PID, start: process.StartIdentity}

	pending := o.screenPending[key]
	if pending.activity != *observation.ActivityClaim() ||
		pending.ruleID != observation.Reading().RuleID {
		o.screenPending[key] = pendingScreenDecision{
			activity:      *observation.ActivityClaim(),
			ruleID:        observation.Reading().RuleID,
			confirmations: 1,
		}

		return false
	}

	pending.confirmations++
	if pending.confirmations < initialScreenConfirmations {
		o.screenPending[key] = pending

		return false
	}

	delete(o.screenPending, key)

	return true
}

func screenObservationMatches(
	session registry.Session,
	identity *registry.ProcessIdentity,
	observation registry.Observation,
) bool {
	screen := session.Observations.Screen

	return screen != nil &&
		screen.Process.Equal(*identity) &&
		screen.Authority == registry.AuthorityScreen &&
		screen.Activity == *observation.ActivityClaim() &&
		screen.RuleID == observation.Reading().RuleID
}

func (o *Observer) prunePendingScreenDecisions(current map[processKey]trackedProcess) {
	for key := range o.screenPending {
		if _, ok := current[key]; !ok {
			delete(o.screenPending, key)
		}
	}
}

func shouldDetectScreen(session registry.Session, at time.Time) bool {
	authority, _ := registry.ActivityAuthority(
		session,
		(adapters.Rules{}).Policy(session.Harness),
		at,
	)

	return authority == registry.AuthorityScreen
}

func screenObservationTime(cycleAt time.Time, capturedAt time.Time) time.Time {
	if capturedAt.Before(cycleAt) {
		return cycleAt
	}

	return capturedAt
}

func preferForegroundProcess(candidate processinfo.Process, current processinfo.Process) bool {
	candidateDirect := isDirectAgentProcess(candidate)

	currentDirect := isDirectAgentProcess(current)
	if candidateDirect != currentDirect {
		return candidateDirect
	}

	candidateLeader := candidate.PID == candidate.ProcessGroupID

	currentLeader := current.PID == current.ProcessGroupID
	if candidateLeader != currentLeader {
		return candidateLeader
	}

	return candidate.PID < current.PID
}

func isDirectAgentProcess(process processinfo.Process) bool {
	if adapters.IsWrapper(process) {
		return false
	}

	_, ok := adapters.ResolveProcess(process)

	return ok
}

func catalogListedProcess(
	entry CatalogEntry,
	processes map[int]processinfo.Process,
) (processinfo.Process, bool) {
	process, ok := processes[entry.ProcessPID]
	if !ok || process.PID <= 0 || process.StartIdentity == "" {
		return process, false
	}

	if executableHarness, known := adapters.FromCommand(
		process.Executable,
	); known &&
		executableHarness != entry.Harness {
		return process, false
	}

	harnessID, ok := resolveHarness(process)

	return process, ok && harnessID == entry.Harness
}

func catalogActivityReport(
	entry CatalogEntry,
	processes map[int]processinfo.Process,
) (*registry.Report, bool) {
	if !entry.Current || entry.Reporter.Integration == "" || !entry.Activity.Valid() {
		return nil, false
	}

	process, ok := catalogListedProcess(entry, processes)
	if !ok {
		return nil, false
	}

	return &registry.Report{
		DetailObservedAt: nil,
		Detail:           nil,
		Reporter:         entry.Reporter,
		Event:            "catalog.activity",
		Lifecycle:        nil,
		Claim:            nil,
		Activity:         new(entry.Activity),
		Process:          processIdentity(process),
		Location:         nil,
		Attributes:       cloneAttributes(entry.Attributes),
		Payload:          nil,
		Listing: &registry.Listing{
			ResumeCommand: append([]string(nil), entry.ResumeCommand...), CWD: entry.CWD,
			ProjectRoot: entry.ProjectRoot, ProcessPID: entry.ProcessPID, Current: entry.Current,
		},
	}, true
}

func processIdentity(process processinfo.Process) *registry.ProcessIdentity {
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

func (o *Observer) initializeTracked(ctx context.Context) error {
	if o.initialized {
		return nil
	}

	sessions, err := o.store.List(ctx, registry.Filter{Presence: registry.PresenceLive})
	if err != nil {
		return fmt.Errorf("listing live sessions: %w", err)
	}

	for _, session := range sessions {
		observation := session.Observations.Process
		if observation == nil || !observation.Sighting.Present ||
			!observation.Sighting.Process.Complete() {
			continue
		}

		process := processinfo.Process{
			PID:            observation.Sighting.Process.PID,
			Name:           "",
			PPID:           observation.Sighting.Process.PPID,
			ProcessGroupID: observation.Sighting.Process.ProcessGroupID,
			Foreground:     observation.Sighting.Process.Foreground,
			StartIdentity:  observation.Sighting.Process.StartIdentity,
			Executable:     observation.Sighting.Process.Executable,
			CWD:            observation.Sighting.Process.CWD,
			TTY:            observation.Sighting.Process.TTY,
			Env:            nil,
			Args:           nil,
		}
		key := processKey{harness: session.Harness, pid: process.PID, start: process.StartIdentity}
		o.tracked[key] = trackedProcess{
			process:      process,
			missingSince: observation.ObservedAt,
			missingCount: defaultMissingSnapshots - 1,
		}
	}

	o.initialized = true

	return nil
}

func (o *Observer) acquireLock() error {
	o.lockMu.Lock()
	if o.running {
		o.lockMu.Unlock()
		return ErrAlreadyRunning
	}

	o.running = true
	o.lockMu.Unlock()

	if o.lockPath == "" {
		return nil
	}

	if err := os.MkdirAll(filepath.Dir(o.lockPath), 0o700); err != nil {
		o.clearRunning()
		return fmt.Errorf("create observer lock directory: %w", err)
	}

	file, err := openObserverLock(o.lockPath)
	if err != nil {
		o.clearRunning()
		return fmt.Errorf("observer already running or lock unavailable: %w", err)
	}

	o.lockMu.Lock()
	o.lockFile = file
	o.lockMu.Unlock()

	return nil
}

func (o *Observer) releaseLock() error {
	o.lockMu.Lock()

	file := o.lockFile

	o.lockFile = nil
	o.running = false
	o.lockMu.Unlock()

	return closeObserverLock(file)
}

func (o *Observer) isProcessTracked(session registry.Session) bool {
	if o == nil || session.Process == nil {
		return false
	}

	if session.Process.StartIdentity != "" {
		if _, ok := o.tracked[processKey{
			harness: session.Harness,
			pid:     session.Process.PID,
			start:   session.Process.StartIdentity,
		}]; ok {
			return true
		}
	}

	for key := range o.tracked {
		if key.harness == session.Harness && key.pid == session.Process.PID {
			if key.start == "" || session.Process.StartIdentity == "" ||
				key.start == session.Process.StartIdentity {
				return true
			}
		}
	}

	return false
}

// reconcileUnobservedSessions retires sessions whose recorded owners no longer
// exist and are not covered by the tracked-process sweep. Sessions without a
// verifiable process or location become unknown while retaining native evidence.
func (o *Observer) reconcileUnobservedSessions(
	ctx context.Context,
	sessions []registry.Session,
	processByPID map[int]processinfo.Process,
	at time.Time,
) ([]registry.Observation, error) {
	observations := make([]registry.Observation, 0)

	var checkErrors []error

	for _, session := range sessions {
		if session.Presence() == registry.PresenceGone {
			continue
		}

		if o.isProcessTracked(session) {
			continue
		}

		if observation, ok := unobservedSessionAbsence(session, processByPID, at); ok {
			observations = append(observations, observation)
			continue
		}

		if session.Process != nil && session.Process.Complete() {
			continue
		}

		presence, err := o.locationPresence(ctx, session.Location)
		if err != nil {
			checkErrors = append(
				checkErrors,
				fmt.Errorf("check session %s location: %w", session.ID, err),
			)
			presence = registry.PresenceUnknown
		}

		reason := "owner_unverified"
		if presence == registry.PresenceGone {
			reason = "location_gone"
		} else {
			presence = registry.PresenceUnknown
		}

		if session.Presence() == presence && session.Decision() != nil &&
			session.Decision().Reason == reason {
			continue
		}

		observations = append(observations, registry.Observation{
			Harness: session.Harness,
			At:      at,
			Subject: registry.ObservationIdentity{
				SessionID:   session.SessionID,
				SessionPath: session.SessionPath,
				CWD:         "",
				Attributes:  nil,
			},
			Evidence: &registry.Verification{Presence: presence, Reason: reason},
		})
	}

	return observations, errors.Join(checkErrors...)
}

func (o *Observer) screenState(
	probe screenProbe,
	capture mux.ScreenCapture,
	at time.Time,
) screenDetection {
	var detection screenDetection

	if capture.Err != nil {
		detection.err = fmt.Errorf(
			"capturing %s pane %s for detection: %w",
			probe.harnessID,
			probe.pane.Location.PaneID,
			capture.Err,
		)

		return detection
	}

	decision := probe.manifest.Evaluate(
		agentstate.NormalizeSnapshot(capture.Snapshot.Text, capture.Snapshot.Title),
	)
	if decision.Activity == registry.ActivityUnknown &&
		decision.Reason == agentstate.ReasonNoRuleMatched &&
		probe.session.Activity() != nil &&
		*probe.session.Activity() != registry.ActivityUnknown {
		return detection
	}

	detection.detected = true
	detection.observation = screenObservation(
		probe.session,
		probe.harnessID,
		probe.identity,
		at,
		screenObservationTime(at, o.now().UTC()),
		decision,
	)

	if probe.manifest.Warning != "" {
		detection.err = fmt.Errorf("%w: %s", errDetectionOverrideInvalid, probe.manifest.Warning)
	}

	return detection
}

func (o *Observer) observeBatch(
	ctx context.Context,
	observations []registry.Observation,
) ([]registry.Session, []bool, error) {
	recorded := make([]bool, len(observations))

	sessions, err := o.store.ObserveBatch(ctx, observations)
	if !errors.Is(err, registry.ErrObservationConflict) {
		if err != nil {
			return sessions, recorded, fmt.Errorf("recording observation batch: %w", err)
		}

		for index := range recorded {
			recorded[index] = true
		}

		return sessions, recorded, nil
	}

	sessions = make([]registry.Session, 0, len(observations))
	observationErrs := []error{fmt.Errorf("atomic observation batch: %w", err)}

	for index, observation := range observations {
		session, observeErr := o.store.Observe(ctx, observation)
		if observeErr != nil {
			observationErrs = append(
				observationErrs,
				fmt.Errorf("observation %d: %w", index, observeErr),
			)

			continue
		}

		recorded[index] = true

		sessions = append(sessions, session)
	}

	return sessions, recorded, errors.Join(observationErrs...)
}

func (o *Observer) clearRunning() {
	o.lockMu.Lock()
	o.running = false
	o.lockMu.Unlock()
}

func (r Result) String() string {
	result := fmt.Sprintf(
		"observations=%d sessions=%d processes=%d panes=%d catalog=%d present=%d gone=%d changed=%d degraded=%t",
		r.Observations,
		r.Sessions,
		r.Processes,
		r.Panes,
		r.Catalog,
		r.Present,
		r.Gone,
		r.Changed,
		r.Degraded,
	)
	if r.Error != "" {
		result += " error=" + strconv.Quote(r.Error)
	}

	return result
}

func (r Result) withDegradation(err error) Result {
	r.Degraded = true

	if r.Error == "" {
		r.Error = err.Error()
	} else {
		r.Error += "; " + err.Error()
	}

	return r
}

func panePlacementObservations(
	inventory cycleInventory, pane mux.Pane, process processinfo.Process, selected bool,
	locationPIDs map[int]bool, at time.Time,
) []registry.Observation {
	var observations []registry.Observation

	for _, candidate := range inventory.harnessProcesses {
		candidateHarness := inventory.harnessByPID[candidate.PID]
		if candidateHarness == "" || locationPIDs[candidate.PID] ||
			((!selected || candidate.PID != process.PID) &&
				!processTiedToPane(candidate, pane, inventory.tree)) {
			continue
		}

		observations = append(
			observations,
			processObservation(candidateHarness, at, &registry.Placement{
				Process:  *processIdentity(candidate),
				Location: paneLocation(pane),
			}),
		)
		locationPIDs[candidate.PID] = true
	}

	return observations
}

func screenObservation(
	session registry.Session,
	harnessID registry.Harness,
	identity *registry.ProcessIdentity,
	at time.Time,
	observedAt time.Time,
	decision agentstate.Decision,
) registry.Observation {
	fallback, fallbackReason := screenFallbackMetadata(session, harnessID, at)

	var subject registry.ObservationIdentity

	return registry.Observation{
		Harness: harnessID,
		At:      observedAt,
		Subject: subject,
		Evidence: (*registry.Reading)(&registry.ScreenObservation{
			Activity:               decision.Activity,
			Detail:                 decision.Detail,
			Authority:              registry.AuthorityScreen,
			Reason:                 decision.Reason,
			RuleID:                 decision.RuleID,
			ManifestSource:         decision.ManifestSource,
			ManifestVersion:        decision.ManifestVersion,
			FallbackForIntegration: fallback,
			FallbackReason:         fallbackReason,
			Process:                *identity,
			ObservedAt:             observedAt,
		}),
	}
}

func processObservation(
	harnessID registry.Harness,
	at time.Time,
	evidence registry.Evidence,
) registry.Observation {
	var subject registry.ObservationIdentity
	return registry.Observation{Harness: harnessID, At: at, Subject: subject, Evidence: evidence}
}
