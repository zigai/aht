//go:build windows

package launch

import (
	"context"
	"os"
	"strings"

	"github.com/zigai/aht/v2/internal/processinfo"
)

func launchProcesses(ctx context.Context, marker []byte) ([]int, error) {
	key, value, ok := strings.Cut(string(marker), "=")
	if !ok || key == "" {
		return nil, nil
	}

	processes, err := processinfo.ListWithEnv(ctx, []string{key}, nil)
	if err != nil {
		return nil, err
	}

	self := os.Getpid()

	var pids []int
	for _, proc := range processes {
		if proc.PID == self {
			continue
		}

		if got, exists := proc.Env[key]; exists && got == value {
			pids = append(pids, proc.PID)
		}
	}

	return pids, nil
}
