package install

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"

	"github.com/zigai/aht/v2/internal/harness"
	"github.com/zigai/aht/v2/pkg/registry"
)

type registeredPlugin struct {
	plan      harness.PluginDirectoryInstallPlan
	harnessID registry.Harness
}

func newRegisteredPlugin(
	plan harness.PluginDirectoryInstallPlan,
	harnessID registry.Harness,
) registeredPlugin {
	return registeredPlugin{plan: plan, harnessID: harnessID}
}

func (p registeredPlugin) install(
	ctx context.Context,
	opts Options,
	plugin pluginDirectoryInstall,
	pluginChanged bool,
	recovered bool,
) (Result, error) {
	registration := p.plan.Registration

	state, err := registration.Inspect(ctx, p.plan.Dir)
	if err != nil {
		return Result{}, fmt.Errorf("inspecting %s registration: %w", registration.ID(), err)
	}

	if state == harness.PluginRegistrationForeign && !opts.Force {
		return Result{}, fmt.Errorf(
			"%w: %s; pass --force to replace it",
			errForeignFile,
			registration.Label(),
		)
	}

	needsWrite := pluginChanged || state != harness.PluginRegistrationCurrent
	changed := needsWrite || recovered
	label := installLabel(p.plan.Label, p.harnessID, "plugin")

	result := Result{
		Harness:  string(p.harnessID),
		Path:     p.plan.Dir,
		Changed:  changed,
		Message:  installMessage(label, changed, opts),
		NextStep: "",
		Snippet:  plugin.snippet(),
		Error:    "",
	}
	if !needsWrite || opts.DryRun {
		return result, nil
	}

	if err := p.apply(ctx, state, plugin, pluginChanged); err != nil {
		return Result{}, err
	}

	return result, nil
}

func (p registeredPlugin) apply(
	ctx context.Context,
	state harness.PluginRegistrationState,
	plugin pluginDirectoryInstall,
	pluginChanged bool,
) error {
	registration := p.plan.Registration
	pluginDir := p.plan.Dir

	if err := registration.EnsureMutable(pluginDir); err != nil {
		return fmt.Errorf("checking whether %s registration is mutable: %w", registration.ID(), err)
	}

	var rollback, commit func() error

	if pluginChanged {
		var err error

		rollback, commit, err = plugin.installStaged()
		if err != nil {
			return err
		}
	}

	fail := func(cause error) error {
		if cleanupErr := registration.CleanupFailedInstall(
			ctx,
			state,
			pluginDir,
		); cleanupErr != nil {
			cause = errors.Join(
				cause,
				fmt.Errorf("cleaning up %s registration: %w", registration.ID(), cleanupErr),
			)
		}

		return rollbackPluginDirectory(rollback, cause)
	}
	if err := registration.Install(ctx, pluginDir); err != nil {
		return fail(fmt.Errorf("installing %s registration: %w", registration.ID(), err))
	}

	if commit == nil {
		return nil
	}

	return commit()
}

func (p registeredPlugin) upgrade(ctx context.Context, opts Options) (Result, error) {
	registration := p.plan.Registration

	state, err := registration.Inspect(ctx, p.plan.Dir)
	if err != nil {
		return Result{}, fmt.Errorf("inspect %s for upgrade: %w", registration.Label(), err)
	}

	switch {
	case state == harness.PluginRegistrationForeign:
		return Result{}, fmt.Errorf("%w: %s", errForeignFile, registration.Label())
	case state == harness.PluginRegistrationDisabled:
		return Result{
			Harness: string(p.harnessID),
			Path:    p.plan.Dir,
			Changed: false,
			Snippet: "",
			Error:   "",
			Message: "registration disabled; preserved",
			NextStep: "enable " + registration.Label() + " through the harness plugin settings; " +
				"upgrade preserves disablement",
		}, nil
	case state == harness.PluginRegistrationMissing,
		state == harness.PluginRegistrationStale && p.plan.UpgradeRegisters:
		return installPluginDirectory(ctx, opts, p.harnessID, p.plan)
	}

	if !opts.DryRun {
		if err := registration.EnsureMutable(p.plan.Dir); err != nil {
			return Result{}, fmt.Errorf("check %s for upgrade: %w", registration.Label(), err)
		}
	}
	// Re-registering through Install can enable disabled plugins or grant new
	// permissions. Refresh their local source while preserving native policy.
	opts.preserveRegistration = true

	result, err := installPluginDirectory(ctx, opts, p.harnessID, p.plan)
	if err == nil && result.Changed {
		result.NextStep = "restart the harness to load updated plugin code; registration and permissions preserved"
	}

	return result, err
}

func (p registeredPlugin) remove(
	ctx context.Context,
	opts Options,
	exists bool,
) (Result, error) {
	registration := p.plan.Registration

	state, err := registration.Inspect(ctx, p.plan.Dir)
	if err != nil {
		return Result{}, fmt.Errorf(
			"inspecting %s registration before removal: %w",
			registration.ID(),
			err,
		)
	}

	if state == harness.PluginRegistrationForeign {
		return Result{}, fmt.Errorf("%w: %s", errForeignFile, registration.Label())
	}

	registered := state != harness.PluginRegistrationMissing

	changed := exists || registered
	if !changed || opts.DryRun {
		return removeResult(p.harnessID, p.plan.Dir, changed, opts), nil
	}

	if err := registration.EnsureMutable(p.plan.Dir); err != nil {
		return Result{}, fmt.Errorf(
			"checking whether %s registration is mutable: %w",
			registration.ID(),
			err,
		)
	}

	var unregister func() error
	if registered {
		unregister = func() error {
			if err := registration.Remove(ctx, p.plan.Dir); err != nil {
				return fmt.Errorf("removing %s registration: %w", registration.ID(), err)
			}

			return nil
		}
	}

	if err := p.removeFiles(exists, unregister); err != nil {
		return Result{}, err
	}

	return removeResult(p.harnessID, p.plan.Dir, true, opts), nil
}

func (p registeredPlugin) removeFiles(exists bool, unregister func() error) error {
	if p.plan.StageRemoval {
		return applyPluginRemoval(p.plan, exists, unregister, nil)
	}

	if unregister != nil {
		if err := unregister(); err != nil {
			return err
		}
	}

	if exists {
		if err := os.RemoveAll(p.plan.Dir); err != nil {
			return fmt.Errorf("removing managed plugin %s: %w", p.plan.Dir, err)
		}
	}

	return nil
}

func (p registeredPlugin) inspect(ctx context.Context) (inspectedArtifact, error) {
	registration := p.plan.Registration

	state, err := registration.Inspect(ctx, p.plan.Dir)
	if err != nil {
		return inspectedArtifact{}, fmt.Errorf(
			"inspecting %s registration status: %w",
			registration.ID(),
			err,
		)
	}

	status := ArtifactMissing

	switch state {
	case harness.PluginRegistrationCurrent:
		status = ArtifactCurrent
	case harness.PluginRegistrationDisabled:
		status = ArtifactDisabled
	case harness.PluginRegistrationStale:
		status = ArtifactStale
	case harness.PluginRegistrationForeign:
		status = ArtifactForeign
	case harness.PluginRegistrationMissing:
	}

	return inspectedArtifact{path: registration.Label(), status: status}, nil
}

func (p registeredPlugin) missingMarker(ctx context.Context, dir string) (bool, error) {
	if p.plan.Registration == nil || p.plan.RequireMarker {
		return false, nil
	}

	info, err := os.Lstat(dir)
	if errors.Is(err, os.ErrNotExist) {
		return false, nil
	}

	if err != nil {
		return false, fmt.Errorf("checking registered plugin directory: %w", err)
	}

	if !info.IsDir() {
		return false, nil
	}

	if _, err := os.Lstat(filepath.Join(dir, harness.ArtifactMarkerFile)); err == nil {
		return false, nil
	} else if !errors.Is(err, os.ErrNotExist) {
		return false, fmt.Errorf("checking registered plugin marker: %w", err)
	}

	registration, err := p.inspect(ctx)
	if err != nil {
		return false, err
	}

	return registration.status == ArtifactCurrent || registration.status == ArtifactStale ||
		registration.status == ArtifactDisabled, nil
}
