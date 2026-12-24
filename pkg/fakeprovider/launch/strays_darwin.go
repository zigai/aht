package launch

import (
	"context"
	"fmt"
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
		return nil, fmt.Errorf("list launch processes: %w", err)
	}

	self := os.Getpid()

	var pids []int

	for _, process := range processes {
		if process.PID != self && process.Env[key] == value {
			pids = append(pids, process.PID)
		}
	}

	return pids, nil
}
