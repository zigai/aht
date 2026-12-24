//go:build windows

package service

import (
	"context"
	"encoding/csv"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode/utf16"
)

const (
	windowsTaskName = "aht-observer"
	windowsFileName = "aht-observer.xml"
	platformName    = "windows"
	managerName     = "task-scheduler"
	schtasksBinary  = "schtasks.exe"
)

var _ backend = (*windowsBackend)(nil)

type windowsBackend struct {
	path     string
	rendered string
	executor CommandExecutor
}

func RenderTaskXML(opts Options) (string, error) {
	normalized, err := resolveOptions(opts)
	if err != nil {
		return "", err
	}

	return renderWindowsTaskXML(normalized), nil
}

func ObserverLogLocation() LogLocation {
	return LogLocation{
		Platform: platformName,
		Manager:  managerName,
		Unit:     windowsTaskName,
		Source:   "none",
	}
}

func platformBackend(opts Options, executor CommandExecutor) (backend, error) {
	rendered, err := RenderTaskXML(opts)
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

	return &windowsBackend{path: path, rendered: rendered, executor: executor}, nil
}

func definitionPath() (string, error) {
	base, err := os.UserConfigDir()
	if err != nil {
		return "", fmt.Errorf("resolve user config directory: %w", err)
	}

	return filepath.Join(base, "aht", windowsFileName), nil
}

func installedArguments(content []byte) ([]string, error) {
	return parseWindowsTaskArguments(content)
}

func (b *windowsBackend) describe() Result {
	return describeDefinition(b.path)
}

func (b *windowsBackend) content() string { return b.rendered }

func (b *windowsBackend) reload(context.Context) error {
	return nil
}

func (b *windowsBackend) load(ctx context.Context) error {
	if err := b.createTask(ctx); err != nil {
		return err
	}

	if output, err := b.executor.Run(
		ctx,
		schtasksBinary,
		"/Run",
		"/TN",
		windowsTaskName,
	); err != nil {
		return wrapManagerError("schtasks run observer", output, err)
	}

	return nil
}

func (b *windowsBackend) restart(ctx context.Context) error {
	endOutput, endErr := b.executor.Run(ctx, schtasksBinary, "/End", "/TN", windowsTaskName)
	if errors.Is(endErr, context.Canceled) || errors.Is(endErr, context.DeadlineExceeded) {
		return fmt.Errorf("stop windows task: %w", endErr)
	}

	if endErr != nil && !taskMissingOrStopped(endOutput) {
		return wrapManagerError("schtasks end observer", endOutput, endErr)
	}

	return b.load(ctx)
}

func (b *windowsBackend) unload(ctx context.Context) error {
	endOutput, endErr := b.executor.Run(ctx, schtasksBinary, "/End", "/TN", windowsTaskName)
	if errors.Is(endErr, context.Canceled) || errors.Is(endErr, context.DeadlineExceeded) {
		return fmt.Errorf("unload windows task: %w", endErr)
	}

	if endErr != nil && !taskMissingOrStopped(endOutput) {
		return wrapManagerError("schtasks end observer", endOutput, endErr)
	}

	delOutput, delErr := b.executor.Run(
		ctx,
		schtasksBinary,
		"/Delete",
		"/TN",
		windowsTaskName,
		"/F",
	)
	if errors.Is(delErr, context.Canceled) || errors.Is(delErr, context.DeadlineExceeded) {
		return fmt.Errorf("delete windows task: %w", delErr)
	}

	if delErr != nil && !serviceMissingOutput(delOutput) {
		return wrapManagerError("schtasks delete observer", delOutput, delErr)
	}

	return nil
}

func (b *windowsBackend) status(ctx context.Context) (runtimeState, error) {
	output, err := b.executor.Run(
		ctx,
		schtasksBinary,
		"/Query",
		"/TN",
		windowsTaskName,
		"/FO",
		"CSV",
		"/NH",
	)
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return runtimeState{}, fmt.Errorf("checking windows task status: %w", err)
		}

		if serviceMissingOutput(output) {
			return runtimeState{Running: false, Loaded: false, Message: "not running"}, nil
		}

		return runtimeState{}, wrapManagerError("checking windows task status", output, err)
	}

	return parseSchtasksQueryCSV(output), nil
}

func (b *windowsBackend) createTask(ctx context.Context) error {
	utf16Path, err := writeTempUTF16TaskXML(b.path, b.rendered)
	if err != nil {
		return err
	}
	defer func() { _ = os.Remove(utf16Path) }()

	if output, err := b.executor.Run(
		ctx,
		schtasksBinary,
		"/Create",
		"/TN",
		windowsTaskName,
		"/XML",
		utf16Path,
		"/F",
	); err != nil {
		return wrapManagerError("schtasks create observer", output, err)
	}

	return nil
}

func writeTempUTF16TaskXML(definitionPath string, content string) (string, error) {
	xmlText := strings.Replace(
		content,
		`<?xml version="1.0"?>`,
		`<?xml version="1.0" encoding="UTF-16"?>`,
		1,
	)
	if !strings.HasPrefix(xmlText, `<?xml`) {
		xmlText = `<?xml version="1.0" encoding="UTF-16"?>` + "\r\n" + xmlText
	}

	units := utf16.Encode([]rune(xmlText))
	buf := make([]byte, 2+len(units)*2)
	buf[0], buf[1] = 0xFF, 0xFE // UTF-16 LE BOM
	for i, u := range units {
		buf[2+i*2] = byte(u)
		buf[2+i*2+1] = byte(u >> 8)
	}

	tempFile, err := os.CreateTemp(filepath.Dir(definitionPath), ".aht-task-*.xml")
	if err != nil {
		return "", fmt.Errorf("create temporary task XML: %w", err)
	}

	tempName := tempFile.Name()
	if _, err := tempFile.Write(buf); err != nil {
		_ = tempFile.Close()
		_ = os.Remove(tempName)

		return "", fmt.Errorf("write temporary task XML: %w", err)
	}

	if err := tempFile.Close(); err != nil {
		_ = os.Remove(tempName)
		return "", fmt.Errorf("close temporary task XML: %w", err)
	}

	return tempName, nil
}

func taskMissingOrStopped(output []byte) bool {
	if serviceMissingOutput(output) {
		return true
	}

	message := strings.ToLower(string(output))

	return strings.Contains(message, "not running") ||
		strings.Contains(message, "currently not running") ||
		strings.Contains(message, "cannot end")
}

func parseSchtasksQueryCSV(output []byte) runtimeState {
	rows, err := csv.NewReader(strings.NewReader(strings.TrimSpace(string(output)))).ReadAll()
	if err != nil || len(rows) == 0 || len(rows[0]) < 3 {
		return runtimeState{Running: false, Loaded: true, Message: "unknown"}
	}

	status := strings.TrimSpace(rows[0][2])
	if strings.EqualFold(status, "running") {
		return runtimeState{Running: true, Loaded: true, Message: "running"}
	}

	return runtimeState{Running: false, Loaded: true, Message: "not running"}
}
