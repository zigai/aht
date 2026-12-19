//go:build !windows

package drivers

import (
	"github.com/zigai/aht/v2/pkg/herdr"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/tern"
	"github.com/zigai/aht/v2/pkg/tmux"
	"github.com/zigai/aht/v2/pkg/zellij"
)

// All returns every driver in precedence order (innermost first).
func All() []mux.Driver {
	return []mux.Driver{herdr.NewDriver(), zellij.NewDriver(), tmux.NewDriver(), tern.NewDriver()}
}
