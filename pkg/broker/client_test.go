package broker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/zigai/aht/v2/internal/brokerserver"
	"github.com/zigai/aht/v2/internal/harness/adapters"
	"github.com/zigai/aht/v2/internal/testdir"
	"github.com/zigai/aht/v2/pkg/broker"
	"github.com/zigai/aht/v2/pkg/registry"
)

var errOther = errors.New("other error")

var _ registry.Store = (*broker.Client)(nil)

func TestClientOfflineReturnsUnavailable(t *testing.T) {
	t.Parallel()

	socketPath := filepath.Join(t.TempDir(), "nonexistent.sock")
	client := broker.NewClient(socketPath)

	if client.SocketPath() != socketPath {
		t.Fatalf("SocketPath() = %q, want %q", client.SocketPath(), socketPath)
	}

	err := client.Ping(t.Context())
	if !broker.IsUnavailable(err) {
		t.Fatalf("Ping() err = %v, want ErrUnavailable", err)
	}

	_, err = client.List(t.Context(), registry.Filter{})
	if !broker.IsUnavailable(err) {
		t.Fatalf("List() err = %v, want ErrUnavailable", err)
	}

	_, err = client.Subscribe(t.Context(), registry.Filter{})
	if !broker.IsUnavailable(err) {
		t.Fatalf("Subscribe() err = %v, want ErrUnavailable", err)
	}
}

func TestIsUnavailable(t *testing.T) {
	t.Parallel()

	if !broker.IsUnavailable(broker.ErrUnavailable) {
		t.Fatal("IsUnavailable(ErrUnavailable) = false, want true")
	}

	wrapped := fmt.Errorf("something: %w", broker.ErrUnavailable)
	if !broker.IsUnavailable(wrapped) {
		t.Fatal("IsUnavailable(wrapped) = false, want true")
	}

	if broker.IsUnavailable(errOther) {
		t.Fatal("IsUnavailable(other) = true, want false")
	}

	if broker.IsUnavailable(io.EOF) {
		t.Fatal("IsUnavailable(io.EOF) = true, want false")
	}

	if broker.IsUnavailable(fmt.Errorf("reading broker response: %w", io.EOF)) {
		t.Fatal("IsUnavailable(wrapped io.EOF) = true, want false")
	}
}

func TestClientMissingResponsePayloadFailsWithProtocol(t *testing.T) {
	t.Parallel()

	operations := map[string]func(ctx context.Context, client *broker.Client) error{
		"get": func(ctx context.Context, client *broker.Client) error {
			_, err := client.Get(ctx, "session-1")
			if err != nil {
				return fmt.Errorf("get: %w", err)
			}

			return nil
		},
		"observe": func(ctx context.Context, client *broker.Client) error {
			_, err := client.Observe(ctx, registry.Observation{})
			if err != nil {
				return fmt.Errorf("observe: %w", err)
			}

			return nil
		},
	}
	for name, operation := range operations {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			client := responseServer(t, func(id string) broker.Response {
				return broker.Response{Version: broker.ProtocolVersion, ID: id, Type: "result"}
			})

			if err := operation(t.Context(), client); !errors.Is(err, broker.ErrProtocol) {
				t.Fatalf("%s error = %v, want ErrProtocol", name, err)
			}
		})
	}
}

func TestClientEmptyListReturnsEmptySlice(t *testing.T) {
	t.Parallel()

	client := responseServer(t, func(id string) broker.Response {
		return broker.Response{Version: broker.ProtocolVersion, ID: id, Type: "result"}
	})

	sessions, err := client.List(t.Context(), registry.Filter{})
	if err != nil {
		t.Fatalf("List error = %v", err)
	}

	if len(sessions) != 0 {
		t.Fatalf("List len = %d, want 0", len(sessions))
	}
}

func TestClientEmptySummaryReturnsEmptySlice(t *testing.T) {
	t.Parallel()

	client := responseServer(t, func(id string) broker.Response {
		return broker.Response{Version: broker.ProtocolVersion, ID: id, Type: "result"}
	})

	summaries, err := client.SummaryWithOptions(
		t.Context(),
		registry.Filter{},
		registry.SummaryOptions{GroupBy: registry.SummaryGroupByProject},
	)
	if err != nil {
		t.Fatalf("SummaryWithOptions error = %v", err)
	}

	if len(summaries) != 0 {
		t.Fatalf("SummaryWithOptions len = %d, want 0", len(summaries))
	}
}

func TestBrokerStoreFallbackParity(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	storePath := filepath.Join(dir, "sessions.json")
	fileStore := registry.NewJournal(storePath, adapters.Rules{})

	running := registry.ActivityRunning

	obs := registry.Observation{
		Harness: registry.Harness("claude"),
		At:      time.Now().UTC(),
		Subject: registry.ObservationIdentity{SessionID: "sess-fallback"},
		Evidence: &registry.Report{
			Claim:    new(registry.PresenceLive),
			Activity: &running,
			Location: &registry.Location{
				Kind:        registry.MultiplexerTmux,
				SessionName: "fallback-tmux",
			},
			Listing: &registry.Listing{ProjectRoot: "/fallback/project"},
		},
	}
	if _, err := fileStore.Observe(t.Context(), obs); err != nil {
		t.Fatal(err)
	}

	// Nonexistent socket forces fallback to durable file store
	socketPath := filepath.Join(dir, "nonexistent.sock")
	bStore := broker.NewStoreForSocket(storePath, socketPath)

	for _, groupBy := range []registry.SummaryGroupBy{
		registry.SummaryGroupByMultiplexerSession,
		registry.SummaryGroupByProject,
		registry.SummaryGroupByHarness,
	} {
		opts := registry.SummaryOptions{GroupBy: groupBy}

		bSum, err := bStore.SummaryWithOptions(t.Context(), registry.Filter{}, opts)
		if err != nil {
			t.Fatalf("fallback summary error for %s: %v", groupBy, err)
		}

		fSum, err := fileStore.SummaryWithOptions(t.Context(), registry.Filter{}, opts)
		if err != nil {
			t.Fatalf("filestore summary error for %s: %v", groupBy, err)
		}

		if len(bSum) != len(fSum) {
			t.Fatalf("len mismatch: fallback=%d fileStore=%d", len(bSum), len(fSum))
		}

		for i := range bSum {
			if bSum[i].GroupKey != fSum[i].GroupKey || bSum[i].Total != fSum[i].Total {
				t.Fatalf("mismatch at %d: fallback=%+v file=%+v", i, bSum[i], fSum[i])
			}
		}
	}
}

func TestBrokerOldJSONRequestDefaultsToMultiplexer(t *testing.T) {
	t.Parallel()

	ctx := t.Context()
	store, socketPath := startBrokerServer(t)

	// Seed two sessions that share the same multiplexer session/server
	// but differ by project and harness, so grouping by multiplexer gives 1 summary,
	// while project or harness grouping would give 2 summaries.
	running := registry.ActivityRunning
	now := time.Now().UTC()
	obs1 := registry.Observation{
		Harness: registry.Harness("claude"),
		At:      now,
		Subject: registry.ObservationIdentity{SessionID: "sess-1"},
		Evidence: &registry.Report{
			Claim:    new(registry.PresenceLive),
			Activity: &running,
			Location: &registry.Location{
				Kind:        registry.MultiplexerTmux,
				ServerID:    "srv1",
				SessionName: "work",
				PaneID:      "%1",
			},
			Listing: &registry.Listing{ProjectRoot: "/repo/one"},
		},
	}
	obs2 := registry.Observation{
		Harness: registry.Harness("codex"),
		At:      now,
		Subject: registry.ObservationIdentity{SessionID: "sess-2"},
		Evidence: &registry.Report{
			Claim:    new(registry.PresenceLive),
			Activity: &running,
			Location: &registry.Location{
				Kind:        registry.MultiplexerTmux,
				ServerID:    "srv1",
				SessionName: "work",
				PaneID:      "%2",
			},
			Listing: &registry.Listing{ProjectRoot: "/repo/two"},
		},
	}

	if _, err := store.Observe(ctx, obs1); err != nil {
		t.Fatal(err)
	}

	if _, err := store.Observe(ctx, obs2); err != nil {
		t.Fatal(err)
	}

	// Send a raw JSON summary request without summary_options
	dialer := net.Dialer{Timeout: time.Second}

	conn, err := dialer.DialContext(ctx, "unix", socketPath)
	if err != nil {
		t.Fatal(err)
	}

	defer func() { _ = conn.Close() }()

	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatal(err)
	}

	reqJSON := fmt.Sprintf(
		`{"version":%d,"id":"req-compat","method":"summary"}`+"\n",
		broker.ProtocolVersion,
	)
	if _, err := conn.Write([]byte(reqJSON)); err != nil {
		t.Fatal(err)
	}

	var resp broker.Response
	if err := json.NewDecoder(conn).Decode(&resp); err != nil {
		t.Fatalf("decode broker response: %v", err)
	}

	if resp.ID != "req-compat" {
		t.Fatalf("resp.ID = %q, want req-compat", resp.ID)
	}

	if resp.Error != nil {
		t.Fatalf("unexpected broker error: %s: %s", resp.Error.Code, resp.Error.Message)
	}

	if len(resp.Summaries) != 1 {
		t.Fatalf(
			"expected 1 summary (multiplexer grouping), got %d: %#v",
			len(resp.Summaries),
			resp.Summaries,
		)
	}

	if resp.Summaries[0].GroupBy != registry.SummaryGroupByMultiplexerSession {
		t.Fatalf(
			"summary GroupBy = %q, want %q",
			resp.Summaries[0].GroupBy,
			registry.SummaryGroupByMultiplexerSession,
		)
	}

	if resp.Summaries[0].Total != 2 {
		t.Fatalf("summary Total = %d, want 2", resp.Summaries[0].Total)
	}
}

func startBrokerServer(t *testing.T) (*registry.MemoryStore, string) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	t.Cleanup(cancel)

	store, err := registry.OpenMemoryStore(
		filepath.Join(t.TempDir(), "state.json"),
		adapters.Rules{},
	)
	if err != nil {
		t.Fatal(err)
	}

	socketDir := testdir.Short(t, "aht-broker-")

	socketPath := filepath.Join(socketDir, "broker.sock")
	ready := make(chan struct{})
	server := brokerserver.New(brokerserver.Options{
		Store:      store,
		SocketPath: socketPath,
		Ready:      ready,
	})
	serverDone := make(chan struct{})

	var serverErr error

	go func() {
		defer close(serverDone)

		serverErr = server.Serve(ctx)
	}()

	t.Cleanup(func() {
		cancel()
		<-serverDone

		if serverErr != nil {
			t.Error(serverErr)
		}
	})

	select {
	case <-ready:
	case <-serverDone:
		t.Fatalf("broker exited before readiness: %v", serverErr)
	case <-time.After(5 * time.Second):
		t.Fatal("broker did not become ready")
	}

	return store, socketPath
}

// responseServer starts a one-shot Unix-socket broker that decodes the first
// request and replies with respond. It skips where Unix sockets are unavailable.
func responseServer(t *testing.T, respond func(id string) broker.Response) *broker.Client {
	t.Helper()

	socketFile, err := os.CreateTemp(t.TempDir(), "aht-broker-")
	if err != nil {
		t.Skipf("creating temporary socket path: %v", err)
	}

	socketPath := socketFile.Name()
	_ = socketFile.Close()
	_ = os.Remove(socketPath)

	t.Cleanup(func() { _ = os.Remove(socketPath) })

	var listenConfig net.ListenConfig

	listener, err := listenConfig.Listen(t.Context(), "unix", socketPath)
	if err != nil {
		t.Skipf("listening on unix socket: %v", err)
	}

	done := make(chan struct{})

	t.Cleanup(func() {
		_ = listener.Close()

		<-done
	})

	go func() {
		defer close(done)

		connection, acceptErr := listener.Accept()
		if acceptErr != nil {
			return
		}

		defer func() { _ = connection.Close() }()

		_ = connection.SetDeadline(time.Now().Add(5 * time.Second))

		var request struct {
			ID string `json:"id"`
		}
		if json.NewDecoder(connection).Decode(&request) != nil {
			return
		}

		resp := respond(request.ID)

		encoded, marshalErr := json.Marshal(resp)
		if marshalErr != nil {
			return
		}

		encoded = append(encoded, '\n')
		_, _ = connection.Write(encoded)
	}()

	return broker.NewClient(socketPath)
}

func TestSocketPathShortensLongStorePath(t *testing.T) {
	t.Setenv(broker.SocketPathEnv, "")

	xdgDir := testdir.Short(t, "aht-xdg-")
	t.Setenv("XDG_RUNTIME_DIR", xdgDir)

	long := filepath.Join(t.TempDir(), strings.Repeat("a", 80), "state.json")
	sock := broker.SocketPath(long)

	if filepath.Dir(sock) != xdgDir {
		t.Fatalf("SocketPath(%q) = %q, want directory %q", long, sock, xdgDir)
	}

	if len(sock) > broker.MaxSocketPathBytes {
		t.Fatalf(
			"SocketPath(%q) = %q (%d bytes), exceeds %d",
			long,
			sock,
			len(sock),
			broker.MaxSocketPathBytes,
		)
	}

	if got := broker.SocketPath(long); got != sock {
		t.Fatalf("SocketPath not deterministic: %q vs %q", got, sock)
	}

	other := filepath.Join(t.TempDir(), strings.Repeat("b", 80), "state.json")
	if got := broker.SocketPath(other); got == sock {
		t.Fatalf("distinct long store paths collided on %q", sock)
	}

	var lc net.ListenConfig

	ln, err := lc.Listen(t.Context(), "unix", sock)
	if err != nil {
		t.Fatalf("Listen(%q): %v", sock, err)
	}

	t.Cleanup(func() {
		_ = ln.Close()
		_ = os.Remove(sock)
	})

	t.Run("unsafe or unavailable XDG_RUNTIME_DIR falls back to user-owned dir", func(t *testing.T) {
		unsafeDir := testdir.Short(t, "aht-unsafe-")
		if err := os.Chmod(unsafeDir, 0o755); err != nil {
			t.Fatal(err)
		}

		linkDir := filepath.Join(t.TempDir(), "xdg-link")
		if err := os.Symlink(xdgDir, linkDir); err != nil {
			t.Fatal(err)
		}

		tooLongDir := "/" + strings.Repeat("r", broker.MaxSocketPathBytes)

		for _, envVal := range []string{"", "relative/xdg", unsafeDir, linkDir, tooLongDir} {
			t.Setenv("XDG_RUNTIME_DIR", envVal)

			fallback := broker.SocketPath(long)
			if len(fallback) > broker.MaxSocketPathBytes {
				t.Fatalf(
					"fallback SocketPath(%q) with XDG_RUNTIME_DIR=%q = %q (%d bytes), exceeds %d",
					long,
					envVal,
					fallback,
					len(fallback),
					broker.MaxSocketPathBytes,
				)
			}

			wantDir := fmt.Sprintf("aht-%d", os.Getuid())
			if filepath.Base(filepath.Dir(fallback)) != wantDir {
				t.Fatalf(
					"fallback SocketPath with XDG_RUNTIME_DIR=%q = %q, want parent %q",
					envVal,
					fallback,
					wantDir,
				)
			}
		}
	})
}
