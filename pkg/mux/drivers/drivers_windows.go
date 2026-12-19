//go:build windows

package drivers

import (
	"github.com/zigai/aht/v2/pkg/herdr"
	"github.com/zigai/aht/v2/pkg/mux"
	"github.com/zigai/aht/v2/pkg/tern"
	"github.com/zigai/aht/v2/pkg/zellij"
)

// All returns every driver supported on Windows in precedence order (innermost first).
func All() []mux.Driver {
	return []mux.Driver{herdr.NewDriver(), zellij.NewDriver(), tern.NewDriver()}
}
