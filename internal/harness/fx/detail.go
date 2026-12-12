package fx

import (
	"strings"

	"github.com/zigai/aht/v2/pkg/registry"
)

func (fxHarness) ActivityDetail(
	event string,
	activity registry.Activity,
	attributes map[string]string,
) *registry.ActivityDetail {
	if activity != registry.ActivityWaiting {
		return nil
	}

	if event == "PermissionRequest" {
		return new(registry.ActivityDetailPermission)
	}

	if event == "Notification" {
		switch strings.ToLower(strings.TrimSpace(attributes["fx_notification_type"])) {
		case "permission_prompt":
			return new(registry.ActivityDetailPermission)
		case "question_prompt", "elicitation_dialog":
			return new(registry.ActivityDetailQuestion)
		}
	}

	return nil
}
