package tmux

import (
	"testing"

	"github.com/zigai/aht/v2/pkg/mux"
)

func TestIsServerProcessSeparatesServersFromClients(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name     string
		comm     string
		args     []string
		isServer bool
	}{
		{name: "renamed server", comm: "tmux: server", args: []string{"tmux"}, isServer: true},
		{name: "daemon flag", comm: "tmux", args: []string{"/usr/bin/tmux", "-D"}, isServer: true},
		{name: "attached client", comm: "tmux", args: []string{"tmux", "attach"}, isServer: false},
		{name: "exited process", comm: "tmux: server", args: nil, isServer: false},
		{name: "other program", comm: "bash", args: []string{"bash"}, isServer: false},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			t.Parallel()

			process := mux.Process{PID: 42, Name: test.comm, Args: test.args}
			if server := isServerProcess(process); server != test.isServer {
				t.Fatalf(
					"isServerProcess(%q, %q) = %t, want %t",
					test.comm,
					test.args,
					server,
					test.isServer,
				)
			}
		})
	}
}
