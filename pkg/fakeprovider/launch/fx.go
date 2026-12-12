package launch

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
)

const (
	fxContextWindow   = 128000
	fxMaxOutputTokens = 8192
)

var (
	errFxEmptyPrompt  = errors.New("fx headless run needs a prompt")
	errFxLaunchConfig = errors.New("fx settings conflict with the fake provider")
)

func fxPlan(paths Paths, model Model) (Plan, error) {
	home := filepath.Join(paths.Root, "fx")

	return Plan{
		Executable: "fx",
		Protocol:   ProtocolOpenAIChat,
		Env: []string{
			"FX_HOME=" + home,
			"AHT_FAKEPROVIDER_API_KEY=" + model.APIKey,
			"FX_AUTO_UPGRADE=0",
			"FX_DISABLE_KEYCHAIN=1",
			"FX_SOUND=0",
			"FX_TEST_SKIP_ONBOARDING=1",
		},
		Files: []File{{
			Path: filepath.Join(home, "settings.json"),
			Update: func(existing []byte) ([]byte, error) {
				return fxSettings(existing, model)
			},
		}},
		Headless: func(prompt string) ([]string, error) {
			if prompt == "" {
				return nil, errFxEmptyPrompt
			}

			return []string{
				"ask",
				"--full-access",
				"--provider",
				ProviderName,
				modelFlag,
				model.Model,
				prompt,
			}, nil
		},
		Interactive: func(prompt string) ([]string, error) {
			args := []string{
				"--provider",
				ProviderName,
				modelFlag,
				model.Model,
			}
			if prompt != "" {
				args = append(args, prompt)
			}

			return args, nil
		},
		ShellTool: Tool{
			Name: "shell",
			Arguments: func(command string) map[string]any {
				return map[string]any{"action": "run", commandField: command}
			},
		},
	}, nil
}

func fxSettings(existing []byte, model Model) ([]byte, error) {
	settings := make(map[string]any)
	if len(bytes.TrimSpace(existing)) > 0 {
		if err := json.Unmarshal(existing, &settings); err != nil {
			return nil, fmt.Errorf("decode fx settings: %w", err)
		}
	}

	providers, err := ensureSettingsObject(settings, "providers")
	if err != nil {
		return nil, err
	}

	models, err := ensureSettingsObject(settings, "models")
	if err != nil {
		return nil, err
	}

	experimental, err := ensureSettingsObject(settings, "experimental")
	if err != nil {
		return nil, err
	}

	providers[ProviderName] = map[string]any{
		"protocol": "openai-chat-completions",
		"base_url": model.Endpoint + "/v1",
		"auth": map[string]any{
			"type": "bearer",
			"env":  "AHT_FAKEPROVIDER_API_KEY",
		},
		"model_defaults": map[string]any{
			"context_window":    fxContextWindow,
			"max_output_tokens": fxMaxOutputTokens,
			"supports_tool_use": true,
		},
	}
	models[ProviderName] = model.Model
	experimental["hooks"] = true

	settings["provider"] = ProviderName
	settings["providers"] = providers
	settings["models"] = models
	settings["experimental"] = experimental

	content, err := json.MarshalIndent(settings, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("encode fx settings: %w", err)
	}

	return append(content, '\n'), nil
}

func ensureSettingsObject(settings map[string]any, key string) (map[string]any, error) {
	value, ok := settings[key]
	if !ok || value == nil {
		return make(map[string]any), nil
	}

	object, ok := value.(map[string]any)
	if !ok {
		return nil, fmt.Errorf("%w: %s is %T", errFxLaunchConfig, key, value)
	}

	return object, nil
}
