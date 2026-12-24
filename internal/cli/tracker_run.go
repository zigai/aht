package cli

import (
	"context"
	"errors"
	"fmt"
	"math"
	"runtime/debug"
	"time"

	"github.com/spf13/cobra"
	"github.com/zigai/naja"

	"github.com/zigai/aht/v2/internal/brokerserver"
	"github.com/zigai/aht/v2/internal/config"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/observer"
	"github.com/zigai/aht/v2/pkg/broker"
	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	realtimeComponentCount = 4
	trackerGCPercent       = 400
	trackerMemoryLimit     = 32 << 20
)

var errObserverRunDegraded = errors.New("observer reconciliation degraded")

//exhaustruct:optional
type trackerRunOptions struct {
	once         bool
	quiet        bool
	interval     time.Duration
	grace        time.Duration
	tombstoneTTL time.Duration
}

type trackerComponentResult struct {
	name string
	err  error
}

func (app *application) newTrackerRunCommand() *cobra.Command {
	o := trackerRunOptions{interval: config.DefaultTrackerInterval}
	screenInspection := true

	var disableScreenInspection bool

	command := &cobra.Command{
		Use:           "run",
		Short:         "Observe agent processes and native sessions",
		Args:          cobra.NoArgs,
		SilenceErrors: true,
		SilenceUsage:  true,
		PreRunE: func(cmd *cobra.Command, _ []string) error {
			cfg, err := app.loadConfig()
			if err != nil {
				return err
			}

			if err := applyTrackerConfig(&o, cmd, cfg); err != nil {
				return err
			}

			disableScreenInspection = cfg.Detection.ScreenInspection != nil &&
				!*cfg.Detection.ScreenInspection
			if cmd.Flags().Changed("screen-inspection") {
				disableScreenInspection = !screenInspection
			}

			if o.interval <= 0 {
				return exitCode(errInvalidTrackerInterval, exitCodeUsage)
			}

			if o.grace < 0 {
				return exitCode(errInvalidTrackerGracePeriod, exitCodeUsage)
			}

			return nil
		},
		RunE: func(cmd *cobra.Command, _ []string) error {
			cfg := app.cfg
			if o.once {
				watcher := observer.New(observer.Options{
					StorePath:               app.resolvedStorePath(),
					Interval:                o.interval,
					GracePeriod:             o.grace,
					Quiet:                   o.quiet,
					DetectionConfigDir:      cfg.Detection.ManifestsDir,
					DisableScreenInspection: disableScreenInspection,
				})

				return app.runObserver(cmd.Context(), o, watcher)
			}

			store, err := registry.OpenMemoryStoreWithOptions(
				app.resolvedStorePath(),
				adapters.Rules{},
				registry.MemoryStoreOptions{TombstoneTTL: o.tombstoneTTL},
			)
			if err != nil {
				return fmt.Errorf("opening in-memory registry: %w", err)
			}
			defer func() {
				if err := store.Close(); err != nil {
					app.warnf("warning: %v\n", err)
				}
			}()

			watcher := observer.New(observer.Options{
				Store:                   store,
				StorePath:               store.Path(),
				Interval:                o.interval,
				GracePeriod:             o.grace,
				Quiet:                   o.quiet,
				DetectionConfigDir:      cfg.Detection.ManifestsDir,
				DisableScreenInspection: disableScreenInspection,
			})
			server := brokerserver.New(brokerserver.Options{
				Store:      store,
				SocketPath: broker.SocketPath(store.Path()),
			})
			app.allowCleanSignalStop = true

			return app.runRealtimeObserver(cmd.Context(), o, watcher, store, server)
		},
	}
	flags := command.Flags()
	flags.BoolVar(&o.once, "once", false, "run one reconciliation cycle")
	flags.DurationVar(
		&o.interval,
		"interval",
		o.interval,
		"reconciliation interval, slower while session state is unchanged",
	)
	flags.DurationVar(&o.grace, "grace-period", o.grace, "absence grace period")
	naja.SetMetavar(flags.Lookup("interval"), "<duration>")
	naja.SetMetavar(flags.Lookup("grace-period"), "<duration>")
	flags.BoolVarP(&o.quiet, "quiet", "q", false, "suppress human cycle output and diagnostics")
	flags.BoolVar(
		&screenInspection,
		"screen-inspection",
		true,
		"enable terminal multiplexer screen inspection",
	)

	return command
}

func applyTrackerConfig(opts *trackerRunOptions, cmd *cobra.Command, cfg config.Config) error {
	if err := applyTrackerIntervals(opts, cmd, cfg); err != nil {
		return err
	}

	if !cmd.Flags().Changed("quiet") && cfg.Tracker.Quiet != nil {
		opts.quiet = *cfg.Tracker.Quiet
	}

	ttl, err := config.TombstoneTTL(cfg)
	if err != nil {
		return exitCode(fmt.Errorf("parsing retention tombstone TTL: %w", err), exitCodeUsage)
	}

	opts.tombstoneTTL = ttl

	return nil
}

func applyTrackerIntervals(opts *trackerRunOptions, cmd *cobra.Command, cfg config.Config) error {
	interval, grace, err := config.TrackerDurations(cfg)
	if err != nil {
		return exitCode(err, exitCodeUsage)
	}

	if !cmd.Flags().Changed("interval") {
		opts.interval = interval
	}

	if !cmd.Flags().Changed("grace-period") {
		opts.grace = grace
	}

	return nil
}

func (app *application) runRealtimeObserver(
	ctx context.Context,
	opts trackerRunOptions,
	watcher *observer.Observer,
	store *registry.MemoryStore,
	server *brokerserver.Server,
) error {
	runCtx, cancel := context.WithCancel(ctx)
	defer cancel()

	// The tracker's heap is small, so collecting less often trades a few
	// megabytes for a quarter of its CPU, while a soft limit caps RSS spikes.
	defer debug.SetGCPercent(debug.SetGCPercent(trackerGCPercent))

	if debug.SetMemoryLimit(-1) == math.MaxInt64 {
		defer debug.SetMemoryLimit(debug.SetMemoryLimit(trackerMemoryLimit))
	}

	results := make(chan trackerComponentResult, realtimeComponentCount)
	run := func(name string, operation func() error) {
		go func() {
			results <- trackerComponentResult{name: name, err: operation()}
		}()
	}
	run("broker", func() error { return server.Serve(runCtx) })
	run("persistence", func() error {
		return store.RunPersistence(runCtx)
	})
	run("observer", func() error { return app.runObserver(runCtx, opts, watcher) })
	run("history", func() error { return app.runHistoryIndexer(runCtx, store, opts.quiet) })

	first := <-results

	cancel()

	all := []trackerComponentResult{first, <-results, <-results, <-results}

	var joined error

	for _, result := range all {
		if result.err == nil {
			continue
		}

		if ctx.Err() != nil && errors.Is(result.err, context.Canceled) {
			continue
		}

		joined = errors.Join(joined, fmt.Errorf("%s: %w", result.name, result.err))
	}

	if joined != nil {
		return joined
	}

	return nil
}

func (app *application) runObserver(
	ctx context.Context,
	opts trackerRunOptions,
	watcher *observer.Observer,
) error {
	if opts.once {
		return app.runObserverOnce(ctx, opts, watcher)
	}

	if !opts.quiet {
		app.warnf("observer started interval=%s grace-period=%s\n", opts.interval, opts.grace)
	}

	handle := func(result observer.Result) error {
		if app.outputJSON {
			return app.writeJSONLine(result)
		}

		if opts.quiet {
			return nil
		}

		return app.writeObserverResult(result)
	}

	var err error
	if opts.quiet && !app.outputJSON {
		err = watcher.Run(ctx)
	} else {
		err = watcher.RunWithResults(ctx, handle)
	}

	if err != nil {
		return fmt.Errorf("observer run: %w", err)
	}

	return nil
}

func (app *application) runObserverOnce(
	ctx context.Context,
	opts trackerRunOptions,
	watcher *observer.Observer,
) error {
	result, err := watcher.RunOnce(ctx)
	if err != nil {
		return fmt.Errorf("observer run once: %w", err)
	}
	// A running tracker expires tombstones continuously; a single cycle has
	// to do it explicitly or its fallback writes would keep them forever.
	if _, err := app.registryClient().GC(ctx, opts.tombstoneTTL); err != nil {
		return fmt.Errorf("expiring tombstones: %w", err)
	}

	var writeErr error
	if app.outputJSON {
		writeErr = app.writeJSON(result)
	} else if !opts.quiet {
		writeErr = app.writeObserverResult(result)
	}

	if writeErr != nil {
		return writeErr
	}

	if !result.Degraded {
		return nil
	}

	if result.Error == "" {
		return errObserverRunDegraded
	}

	return fmt.Errorf("%w: %s", errObserverRunDegraded, result.Error)
}

func (app *application) writeObserverResult(result observer.Result) error {
	if err := app.writef(
		"observations=%d sessions=%d processes=%d panes=%d catalog=%d\n",
		result.Observations, result.Sessions, result.Processes, result.Panes, result.Catalog,
	); err != nil {
		return err
	}

	if err := app.writef(
		"present=%d gone=%d changed=%d degraded=%t\n",
		result.Present, result.Gone, result.Changed, result.Degraded,
	); err != nil {
		return err
	}

	if result.Error != "" {
		return app.writeHumanDetails([]humanDetail{{label: "Error", value: result.Error}})
	}

	return nil
}
