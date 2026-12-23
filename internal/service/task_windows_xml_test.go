package service

import (
	"slices"
	"strings"
	"testing"
	"time"
)

func TestWindowsTaskXMLRoundTrip(t *testing.T) {
	t.Parallel()

	opts := Options{
		Binary:      `C:\Program Files\AHT\aht.exe`,
		StorePath:   `C:\Users\Alice & Bob\AppData\Local\aht\state.json`,
		Interval:    time.Second,
		GracePeriod: 5 * time.Second,
		ConfigPath:  `C:\Users\Alice\config with "quotes".toml`,
	}

	rendered := renderWindowsTaskXML(opts)
	if !isManaged(rendered) {
		t.Fatalf("rendered task XML not recognized by isManaged:\n%s", rendered)
	}

	if !strings.Contains(rendered, "<LogonTrigger>") ||
		!strings.Contains(rendered, "<Hidden>true</Hidden>") ||
		!strings.Contains(rendered, "<ExecutionTimeLimit>PT0S</ExecutionTimeLimit>") {
		t.Fatalf("missing required Task Scheduler settings:\n%s", rendered)
	}

	args, err := parseWindowsTaskArguments([]byte(rendered))
	if err != nil {
		t.Fatalf("parseWindowsTaskArguments failed: %v", err)
	}

	want := trackerCommand(opts)
	if !slices.Equal(args, want) {
		t.Fatalf("round-trip args mismatch:\ngot:  %#v\nwant: %#v", args, want)
	}

	recovered, err := recoverOptions(args, opts.Binary)
	if err != nil {
		t.Fatalf("recoverOptions failed: %v", err)
	}

	if recovered.StorePath != opts.StorePath ||
		recovered.Interval != opts.Interval ||
		recovered.GracePeriod != opts.GracePeriod ||
		recovered.ConfigPath != opts.ConfigPath {
		t.Fatalf("recovered options = %+v, want %+v", recovered, opts)
	}
}
