//go:build !windows

package tmux

import (
	"context"
	"fmt"
	"path/filepath"
	"strings"

	gotmux "github.com/zigai/gotmux/tmux"
)

type serverSpec struct {
	identity string
	//exhaustruct:optional
	client *gotmux.Server
}

func isBinaryName(name string) bool {
	base := filepath.Base(name)
	if base == "tmux" || base == "tmux:" || strings.HasPrefix(base, "tmux: server") {
		return true
	}

	clean := strings.TrimSuffix(strings.TrimSuffix(base, ".bin"), ".real")

	return clean == "tmux" || clean == "tmux:"
}

func discoverServers(ctx context.Context, opts ListOptions) ([]serverSpec, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("discover tmux servers: %w", err)
	}

	sockets := opts.SocketPaths
	if sockets == nil {
		var err error

		sockets, err = gotmux.DiscoverSockets()
		if err != nil {
			return nil, fmt.Errorf("discover tmux sockets: %w", err)
		}
	}

	servers := make([]serverSpec, 0, len(sockets)+1)
	seen := make(map[string]struct{}, len(sockets)+1)
	add := func(server serverSpec) {
		// Sockets are found as paths but processes as -L names; compare both as
		// paths so one server is queried once.
		server = resolveServerSpec(server.identity)
		if _, exists := seen[server.identity]; exists {
			return
		}

		seen[server.identity] = struct{}{}
		servers = append(servers, server)
	}

	if socket := tmuxServerSocket(opts.Env.TMUX); socket != "" {
		add(serverSpec{identity: socket})
	}

	for _, socket := range sockets {
		if socket != "" {
			add(serverSpec{identity: socket})
		}
	}

	// gotmux discovers standard socket directories. Process inspection remains
	// a fallback for custom -S paths outside those directories; it can only
	// recover paths that the OS exposes in the server's process arguments.
	for _, process := range opts.Processes {
		if !isServerProcess(process) {
			continue
		}

		server, ok := serverSpecFromArgs(process.Args)
		if !ok {
			continue
		}

		add(server)
	}

	return servers, nil
}

func resolveServerSpec(identity string) serverSpec {
	cfg, err := gotmuxConfigForIdentity(identity)
	if err != nil {
		return serverSpec{identity: identity}
	}

	server, err := gotmux.New(cfg)
	if err != nil {
		return serverSpec{identity: identity}
	}

	return serverSpec{identity: server.Endpoint().String(), client: server}
}

func serverSpecFromArgs(args []string) (serverSpec, bool) {
	if len(args) == 0 {
		return serverSpec{}, false
	}

	base := filepath.Base(args[0])
	if !isBinaryName(base) {
		return serverSpec{}, false
	}

	parsed, err := gotmux.ParseCommandLine(args[1:])
	if err != nil {
		return serverSpec{}, false
	}

	if socket := parsed.Config.SocketPath; socket != "" {
		return serverSpec{identity: socket}, true
	}

	if name := parsed.Config.SocketName; name != "" {
		return serverSpec{identity: "-L:" + name}, true
	}

	return serverSpec{identity: "default"}, true
}
