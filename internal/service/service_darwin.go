//go:build darwin

package service

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"
)

const (
	darwinLabel     = "dev.zigai.aht.observer"
	darwinPlistName = "dev.zigai.aht.observer.plist"
	platformName    = "darwin"
	managerName     = "launchctl"
)

var (
	_ backend = (*darwinBackend)(nil)

	errInvalidPlistText    = errors.New("invalid XML text for launch agent plist")
	errMissingLaunchdState = errors.New("launchctl did not report a state")
)

type darwinBackend struct {
	path     string
	rendered string
	domain   string
	executor CommandExecutor
}

func RenderLaunchAgent(opts Options) (string, error) {
	normalized, err := resolveOptions(opts)
	if err != nil {
		return "", err
	}

	args := trackerCommand(normalized)

	var b strings.Builder
	b.WriteString("<?xml version=\"1.0\" encoding=\"UTF-8\"?>\n")
	b.WriteString(
		"<!-- " + ManagedMarker + " -->\n<!-- version: " + strconv.Itoa(ManagedVersion) + " -->\n",
	)
	b.WriteString(
		"<!DOCTYPE plist PUBLIC \"-//Apple//DTD PLIST 1.0//EN\" \"http://www.apple.com/DTDs/PropertyList-1.0.dtd\">\n",
	)
	b.WriteString("<plist version=\"1.0\"><dict>\n")
	b.WriteString("<key>Label</key>")

	if err := writePlistString(&b, darwinLabel); err != nil {
		return "", fmt.Errorf("render launch agent label: %w", err)
	}

	b.WriteString("<key>ProgramArguments</key><array>\n")

	for _, arg := range args {
		if err := writePlistString(&b, arg); err != nil {
			return "", fmt.Errorf("render launch agent argument: %w", err)
		}
	}

	b.WriteString("</array>\n<key>RunAtLoad</key><true/>\n")
	b.WriteString("<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>\n")
	b.WriteString("</dict></plist>\n")

	return b.String(), nil
}

func ObserverLogLocation() LogLocation {
	return LogLocation{
		Platform: platformName,
		Manager:  managerName,
		Unit:     darwinLabel,
		Source:   "none",
	}
}

func platformBackend(opts Options, executor CommandExecutor) (backend, error) {
	rendered, err := RenderLaunchAgent(opts)
	if err != nil {
		return nil, err
	}

	return definitionBackend(rendered, executor)
}

func definitionBackend(rendered string, executor CommandExecutor) (backend, error) {
	path, err := definitionPath()
	if err != nil {
		return nil, err
	}

	return &darwinBackend{
		path:     path,
		rendered: rendered,
		domain:   fmt.Sprintf("gui/%d", os.Getuid()),
		executor: executor,
	}, nil
}

func definitionPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve home directory: %w", err)
	}

	return filepath.Join(home, "Library", "LaunchAgents", darwinPlistName), nil
}

func (b *darwinBackend) describe() Result {
	return describeDefinition(b.path)
}
func (b *darwinBackend) content() string              { return b.rendered }
func (b *darwinBackend) reload(context.Context) error { return nil }
func (b *darwinBackend) load(ctx context.Context) error {
	if output, err := b.executor.Run(ctx, "launchctl", "bootstrap", b.domain, b.path); err != nil {
		return wrapManagerError("launchctl bootstrap observer", output, err)
	}

	return nil
}

func (b *darwinBackend) restart(ctx context.Context) error {
	if err := b.unload(ctx); err != nil {
		return err
	}

	return b.load(ctx)
}

func (b *darwinBackend) unload(ctx context.Context) error {
	output, err := b.executor.Run(ctx, "launchctl", "bootout", b.domain, b.path)
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return fmt.Errorf("unload launchd service: %w", err)
	}

	if err != nil && !serviceMissingOutput(output) {
		return wrapManagerError("launchctl bootout observer", output, err)
	}

	return nil
}

func (b *darwinBackend) status(ctx context.Context) (runtimeState, error) {
	output, err := b.executor.Run(ctx, "launchctl", "print", b.domain+"/"+darwinLabel)
	if err == nil {
		for line := range strings.Lines(string(output)) {
			if state, ok := strings.CutPrefix(strings.TrimSpace(line), "state = "); ok {
				return runtimeState{
					Running: state == "running",
					Loaded:  true,
					Message: state,
				}, nil
			}
		}

		return runtimeState{}, errMissingLaunchdState
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return runtimeState{}, fmt.Errorf("checking launchd service status: %w", err)
	}
	// Missing-service diagnostics are distinct from an unavailable GUI domain,
	// insufficient privileges, or a failure to execute launchctl itself.
	if _, exited := errors.AsType[*exec.ExitError](
		err,
	); exited &&
		strings.Contains(strings.ToLower(string(output)), "could not find service") {
		return runtimeState{
			Running: false,
			Loaded:  false,
			Message: "not running",
		}, nil
	}

	return runtimeState{}, wrapManagerError("checking launchd service status", output, err)
}

func writePlistString(b *strings.Builder, value string) error {
	if !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool {
		return r != '\t' && r != '\n' && r != '\r' &&
			(r < 0x20 || r == 0xfffe || r == 0xffff)
	}) {
		return errInvalidPlistText
	}

	b.WriteString("<string>")

	if err := xml.EscapeText(b, []byte(value)); err != nil {
		return fmt.Errorf("encode plist text: %w", err)
	}

	b.WriteString("</string>\n")

	return nil
}
