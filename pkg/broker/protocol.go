package broker

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/zigai/aht/v2/pkg/registry"
)

const (
	// ProtocolVersion is the current newline-delimited JSON protocol version.
	ProtocolVersion = 2

	MethodPing            = "ping"
	MethodObserve         = "observe"
	MethodObserveBatch    = "observe_batch"
	MethodList            = "list"
	MethodGet             = "get"
	MethodSummary         = "summary"
	MethodFilteredSummary = "filtered_summary"
	MethodGC              = "gc"
	MethodSubscribe       = "subscribe"
	MethodReset           = "reset"
)

const (
	ResponseResult    = "result"
	ResponseSnapshot  = "snapshot"
	ResponseHeartbeat = "heartbeat"
	ResponseError     = "error"
)

// Error codes carried in [Error.Code].
const (
	CodeBusy                = "busy"
	CodeNotFound            = "not_found"
	CodeObservationConflict = "observation_conflict"
	CodeProcessEnded        = "process_ended"
	CodeHarnessRequired     = "harness_required"
	CodeInvalidObservation  = "invalid_observation"
	CodeUnknownHarness      = "unknown_harness"
	CodeObservationIdentity = "observation_identity"
	CodeUnknownPresence     = "unknown_presence"
	CodeUnknownActivity     = "unknown_activity"
	CodeUnsupportedGroupBy  = "unsupported_group_by"
	CodeCorruptStore        = "corrupt_store"
	CodeJournalTooLarge     = "journal_too_large"
	CodeStoreTooLarge       = "store_too_large"
	CodeStoreClosed         = "store_closed"
	CodeCanceled            = "canceled"
	CodeOperationFailed     = "operation_failed"
	CodeInvalidJSON         = "invalid_json"
	CodeInvalidRequest      = "invalid_request"
	CodeResponseTooLarge    = "response_too_large"
)

// SocketPathEnv overrides the broker socket used by clients and integrations.
const SocketPathEnv = "AHT_SOCKET"

const shortSocketHexBytes = 8

var (
	ErrUnavailable = errors.New("aht broker unavailable")
	// ErrBusy means the broker refused a connection because all slots are occupied.
	ErrBusy = errors.New("aht broker busy")
	// ErrNoReply means a request attempt lost its transport before a reply; the
	// request may or may not have been applied.
	ErrNoReply      = errors.New("aht broker request sent without reply")
	ErrStreamClosed = errors.New("aht broker stream closed")
	ErrProtocol     = errors.New("aht broker protocol error")
)

var classifiedCodes = []struct {
	code string
	err  error
	// wrapped names sentinels the registry always wraps around err, so the
	// remote error matches them too.
	wrapped []error
}{
	{code: CodeBusy, err: ErrBusy, wrapped: nil},
	{code: CodeNotFound, err: registry.ErrSessionNotFound, wrapped: nil},
	{code: CodeObservationConflict, err: registry.ErrObservationConflict, wrapped: nil},
	{code: CodeProcessEnded, err: registry.ErrProcessEnded, wrapped: nil},
	// The first match wins, so this precedes the invalid observation it wraps.
	{
		code:    CodeHarnessRequired,
		err:     registry.ErrHarnessRequired,
		wrapped: []error{registry.ErrInvalidObservation},
	},
	{code: CodeInvalidObservation, err: registry.ErrInvalidObservation, wrapped: nil},
	{code: CodeUnknownHarness, err: registry.ErrUnknownHarness, wrapped: nil},
	{code: CodeObservationIdentity, err: registry.ErrObservationIdentity, wrapped: nil},
	{code: CodeUnknownPresence, err: registry.ErrUnknownPresence, wrapped: nil},
	{code: CodeUnknownActivity, err: registry.ErrUnknownActivity, wrapped: nil},
	{code: CodeUnsupportedGroupBy, err: registry.ErrUnsupportedGroupBy, wrapped: nil},
	{code: CodeCorruptStore, err: registry.ErrCorruptStore, wrapped: nil},
	{code: CodeJournalTooLarge, err: registry.ErrJournalTooLarge, wrapped: nil},
	{code: CodeStoreTooLarge, err: registry.ErrStoreTooLarge, wrapped: nil},
	{code: CodeStoreClosed, err: registry.ErrStoreClosed, wrapped: nil},
}

// Request is one broker RPC. Subscribe keeps the connection open after the
// initial response and streams Snapshot frames.
type Request struct {
	Version        int                     `json:"version"`
	ID             string                  `json:"id,omitempty"`
	Method         string                  `json:"method"`
	Observation    *registry.Observation   `json:"observation,omitempty"`
	Observations   []registry.Observation  `json:"observations,omitempty"`
	Filter         registry.Filter         `json:"filter,omitzero"`
	SessionID      string                  `json:"session_id,omitempty"`
	DeleteAfter    time.Duration           `json:"delete_after,omitempty"`
	SummaryOptions registry.SummaryOptions `json:"summary_options,omitzero"`
}

// Response is one broker result or subscription frame.
type Response struct {
	Version   int                     `json:"version"`
	ID        string                  `json:"id,omitempty"`
	Type      string                  `json:"type"`
	Error     *Error                  `json:"error,omitempty"`
	Session   *registry.Session       `json:"session,omitempty"`
	Sessions  []registry.Session      `json:"sessions,omitempty"`
	Summaries []registry.Summary      `json:"summaries,omitempty"`
	Snapshot  *registry.StateSnapshot `json:"snapshot,omitempty"`
	GC        *registry.GCResult      `json:"gc,omitempty"`
	Reset     *registry.ResetResult   `json:"reset,omitempty"`
	Now       time.Time               `json:"now,omitzero"`
}

type Error struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// SocketPath returns the local socket for one registry snapshot path.
func SocketPath(storePath string) string {
	return SocketPathWithEnv(storePath, os.Getenv)
}

// SocketPathWithEnv resolves the local socket path using getenv for environment overrides.
func SocketPathWithEnv(storePath string, getenv func(string) string) string {
	if getenv == nil {
		getenv = os.Getenv
	}

	if override := getenv(SocketPathEnv); override != "" {
		return override
	}

	if storePath == "" {
		storePath = registry.DefaultStorePath()
	}

	cleaned := filepath.Clean(storePath)

	candidate := cleaned + ".sock"
	if len(candidate) <= MaxSocketPathBytes {
		return candidate
	}

	canonical := cleaned
	if abs, err := filepath.Abs(cleaned); err == nil {
		canonical = abs
	}

	sum := sha256.Sum256([]byte(canonical))
	name := fmt.Sprintf("aht-%s.sock", hex.EncodeToString(sum[:shortSocketHexBytes]))

	return filepath.Join(shortSocketDir(name, getenv), name)
}

func DefaultSocketPath() string {
	return SocketPath("")
}

// ErrorCode returns the wire code for an operation failure. [RemoteError]
// maps classified codes back to the same errors.
func ErrorCode(err error) string {
	for _, classified := range classifiedCodes {
		if errors.Is(err, classified.err) {
			return classified.code
		}
	}

	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return CodeCanceled
	}

	return CodeOperationFailed
}
