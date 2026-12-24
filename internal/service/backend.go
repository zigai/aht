package service

import "context"

type backend interface {
	describe() Result
	content() string
	reload(ctx context.Context) error
	load(ctx context.Context) error
	restart(ctx context.Context) error
	unload(ctx context.Context) error
	status(ctx context.Context) (runtimeState, error)
}

type runtimeState struct {
	Running bool
	Loaded  bool
	Message string
}
