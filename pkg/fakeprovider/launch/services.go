package launch

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os"
	"strconv"
	"time"

	"github.com/zigai/aht/v2/internal/service"
	"github.com/zigai/aht/v2/pkg/broker"
)

const pollInterval = 20 * time.Millisecond

func (h *Harness) StartTracker(ctx context.Context) error {
	if h.aht == "" {
		return errNoAHT
	}

	if h.tracker != nil {
		return errTrackerAlreadyRunning
	}

	p, err := h.startProcess(ctx, "tracker", h.aht, service.TrackerArgs(h.Store, 0, 0)...)
	if err != nil {
		return err
	}

	h.tracker = p
	if err := p.waitForSocket(ctx, h.trackerSocket()); err != nil {
		return errors.Join(err, h.stopTracker())
	}

	return nil
}

func (h *Harness) startService(
	ctx context.Context,
	index int,
	spec Service,
) error {
	name := "service-" + strconv.Itoa(index)

	if spec.Address != "" {
		if _, _, err := net.SplitHostPort(spec.Address); err != nil {
			return fmt.Errorf("%s address %q: %w", name, spec.Address, err)
		}
	}

	p, err := h.startProcess(ctx, name, h.Executable, spec.Args...)
	if err != nil {
		return err
	}

	h.services = append(h.services, p)

	if spec.Address == "" {
		return nil
	}

	return p.waitForAddress(ctx, spec.Address)
}

func (h *Harness) stopTracker() error {
	if h.tracker == nil {
		return nil
	}

	err := h.tracker.stop()
	h.tracker = nil

	return err
}

func (h *Harness) trackerSocket() string {
	return broker.SocketPathWithEnv(h.Store, func(name string) string {
		value, _ := envValue(h.Env, name)
		return value
	})
}

func (p *process) waitForAddress(ctx context.Context, address string) error {
	var dialer net.Dialer

	return p.waitReady(ctx, "on "+address, func() (bool, error) {
		if conn, err := dialer.DialContext(ctx, "tcp", address); err == nil {
			if err := conn.Close(); err != nil {
				return false, fmt.Errorf("close probe connection to %s: %w", address, err)
			}

			return true, nil
		}

		return false, nil
	})
}

func (p *process) waitForSocket(ctx context.Context, path string) error {
	return p.waitReady(ctx, "socket "+path, func() (bool, error) {
		info, err := os.Stat(path)
		return err == nil && info.Mode()&os.ModeSocket != 0, nil
	})
}

func (p *process) waitReady(ctx context.Context, label string, probe func() (bool, error)) error {
	ticker := time.NewTicker(pollInterval)
	defer ticker.Stop()

	for {
		ready, err := probe()
		if err != nil {
			return err
		}

		if ready {
			return nil
		}

		select {
		case <-ctx.Done():
			return fmt.Errorf(
				"wait for %s %s (log %s): %w",
				p.name,
				label,
				p.logPath,
				ctx.Err(),
			)
		case <-p.done:
			return fmt.Errorf(
				"%s (log %s): %w",
				p.name,
				p.logPath,
				errors.Join(errExitedEarly, p.waitErr),
			)
		case <-ticker.C:
		}
	}
}
