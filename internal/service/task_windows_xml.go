package service

import (
	"bytes"
	"encoding/xml"
	"errors"
	"fmt"
	"strconv"
	"strings"
)

var errInvalidTaskXML = errors.New("invalid Windows scheduled task XML")

type windowsTaskXML struct {
	Actions struct {
		Exec struct {
			Command   string `xml:"Command"`
			Arguments string `xml:"Arguments"`
		} `xml:"Exec"`
	} `xml:"Actions"`
}

func renderWindowsTaskXML(opts Options) string {
	args := joinWindowsArgs(configuredTrackerArgs(opts))

	return strings.Join([]string{
		`<?xml version="1.0"?>`,
		"<!-- " + ManagedMarker + " -->",
		"<!-- version: " + strconv.Itoa(ManagedVersion) + " -->",
		`<Task version="1.2" xmlns="http://schemas.microsoft.com/windows/2004/02/mit/task">`,
		`  <Triggers>`,
		`    <LogonTrigger>`,
		`      <Enabled>true</Enabled>`,
		`    </LogonTrigger>`,
		`  </Triggers>`,
		`  <Settings>`,
		`    <MultipleInstancesPolicy>IgnoreNew</MultipleInstancesPolicy>`,
		`    <DisallowStartIfOnBatteries>false</DisallowStartIfOnBatteries>`,
		`    <StopIfGoingOnBatteries>false</StopIfGoingOnBatteries>`,
		`    <AllowStartOnDemand>true</AllowStartOnDemand>`,
		`    <Enabled>true</Enabled>`,
		`    <Hidden>true</Hidden>`,
		`    <ExecutionTimeLimit>PT0S</ExecutionTimeLimit>`,
		`    <RestartOnFailure>`,
		`      <Interval>PT30S</Interval>`,
		`      <Count>999</Count>`,
		`    </RestartOnFailure>`,
		`  </Settings>`,
		`  <Actions Context="Author">`,
		`    <Exec>`,
		`      <Command>` + escapeXMLText(opts.Binary) + `</Command>`,
		`      <Arguments>` + escapeXMLText(args) + `</Arguments>`,
		`    </Exec>`,
		`  </Actions>`,
		`</Task>`,
		"",
	}, "\n")
}

func parseWindowsTaskArguments(content []byte) ([]string, error) {
	var task windowsTaskXML
	if err := xml.Unmarshal(content, &task); err != nil {
		return nil, fmt.Errorf("%w: %w", errInvalidTaskXML, err)
	}

	command := strings.TrimSpace(task.Actions.Exec.Command)
	if command == "" {
		return nil, fmt.Errorf("%w: missing Exec.Command", errInvalidTaskXML)
	}

	parsed := splitWindowsArgs(task.Actions.Exec.Arguments)
	args := make([]string, 0, len(parsed)+1)
	args = append(args, command)
	args = append(args, parsed...)

	return args, nil
}

func escapeXMLText(value string) string {
	var buf bytes.Buffer

	_ = xml.EscapeText(&buf, []byte(value))

	return buf.String()
}

func joinWindowsArgs(args []string) string {
	quoted := make([]string, 0, len(args))
	for _, arg := range args {
		quoted = append(quoted, quoteWindowsArg(arg))
	}

	return strings.Join(quoted, " ")
}

func quoteWindowsArg(arg string) string {
	if arg == "" {
		return `""`
	}

	if !strings.ContainsAny(arg, " \t\"") {
		return arg
	}

	var b strings.Builder
	b.WriteByte('"')

	backslashes := 0

	for i := range len(arg) {
		switch arg[i] {
		case '\\':
			backslashes++
		case '"':
			b.WriteString(strings.Repeat(`\`, backslashes*2+1))
			b.WriteByte('"')

			backslashes = 0
		default:
			if backslashes > 0 {
				b.WriteString(strings.Repeat(`\`, backslashes))
				backslashes = 0
			}

			b.WriteByte(arg[i])
		}
	}

	if backslashes > 0 {
		b.WriteString(strings.Repeat(`\`, backslashes*2))
	}

	b.WriteByte('"')

	return b.String()
}

func splitWindowsArgs(cmdLine string) []string {
	var (
		args []string
		b    strings.Builder
	)

	inQuotes := false
	hasToken := false
	i := 0
	n := len(cmdLine)

	for i < n {
		c := cmdLine[i]
		if !inQuotes && (c == ' ' || c == '\t') {
			if hasToken {
				args = append(args, b.String())
				b.Reset()

				hasToken = false
			}

			i++

			continue
		}

		hasToken = true

		if c == '\\' {
			i, inQuotes = consumeWindowsBackslashes(cmdLine, i, inQuotes, &b)

			continue
		}

		if c == '"' {
			inQuotes = !inQuotes
			i++

			continue
		}

		b.WriteByte(c)

		i++
	}

	if hasToken {
		args = append(args, b.String())
	}

	return args
}

func consumeWindowsBackslashes(
	cmdLine string,
	start int,
	inQuotes bool,
	b *strings.Builder,
) (int, bool) {
	i := start
	n := len(cmdLine)

	backslashes := 0
	for i < n && cmdLine[i] == '\\' {
		backslashes++
		i++
	}

	if i < n && cmdLine[i] == '"' {
		b.WriteString(strings.Repeat(`\`, backslashes/2))

		if backslashes%2 == 0 {
			inQuotes = !inQuotes
		} else {
			b.WriteByte('"')
		}

		return i + 1, inQuotes
	}

	b.WriteString(strings.Repeat(`\`, backslashes))

	return i, inQuotes
}
