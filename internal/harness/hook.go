package harness

import (
	"context"
	"encoding/json"

	"github.com/zigai/aht/v2/pkg/registry"
)

type HookInvocation struct {
	Event      string
	RawPayload json.RawMessage
	Payload    map[string]any
	ParentArgs []string
}

type HookResult struct {
	Report    registry.Observation
	HasReport bool
	Response  map[string]any
}

type HookAdapter interface {
	HandleHook(ctx context.Context, invocation HookInvocation) (HookResult, error)
}
