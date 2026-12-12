package launch

import (
	"errors"
	"fmt"
	"path/filepath"

	"github.com/pelletier/go-toml/v2"
)

var (
	errJcodeEmptyPrompt  = errors.New("jcode headless run needs a prompt")
	errJcodeLaunchConfig = errors.New("jcode config conflicts with the fake provider")
)

func jcodePlan(paths Paths, model Model) (Plan, error) {
	home := filepath.Join(paths.Root, "jcode")
	socket := filepath.Join(paths.Root, "jcode.sock")

	return Plan{
		Executable: "jcode",
		Protocol:   ProtocolOpenAIChat,
		Env: []string{
			"JCODE_HOME=" + home,
			"JCODE_NO_TELEMETRY=1",
			"AHT_FAKEPROVIDER_API_KEY=" + model.APIKey,
		},
		Files: []File{{
			Path: filepath.Join(home, "config.toml"),
			Update: func(existing []byte) ([]byte, error) {
				return jcodeConfig(existing, model)
			},
		}},
		Headless: func(prompt string) ([]string, error) {
			if prompt == "" {
				return nil, errJcodeEmptyPrompt
			}

			return []string{
				"--no-update",
				"--no-selfdev",
				"--socket",
				socket,
				"--provider-profile",
				ProviderName,
				modelFlag,
				model.Model,
				"-C",
				paths.Work,
				"run",
				prompt,
			}, nil
		},
		Interactive: func(_ string) ([]string, error) {
			return []string{
				"--no-update",
				"--no-selfdev",
				"--socket",
				socket,
				"--provider-profile",
				ProviderName,
				modelFlag,
				model.Model,
				"-C",
				paths.Work,
			}, nil
		},
		ShellTool: Tool{
			Name: "bash",
			Arguments: func(command string) map[string]any {
				return map[string]any{commandField: command}
			},
		},
	}, nil
}

func jcodeConfig(existing []byte, model Model) ([]byte, error) {
	config := make(map[string]any)
	if len(existing) > 0 {
		if err := toml.Unmarshal(existing, &config); err != nil {
			return nil, fmt.Errorf("decode jcode config: %w", err)
		}
	}

	providers := make(map[string]any)

	if value, ok := config["providers"]; ok {
		table, ok := value.(map[string]any)
		if !ok {
			return nil, fmt.Errorf("%w: providers is %T", errJcodeLaunchConfig, value)
		}

		providers = table
	}

	providers[ProviderName] = map[string]any{
		"type":             "openai-compatible",
		"base_url":         model.Endpoint + "/v1",
		"auth":             "bearer",
		"api_key_env":      "AHT_FAKEPROVIDER_API_KEY",
		"default_model":    model.Model,
		"requires_api_key": true,
	}
	config["providers"] = providers

	content, err := toml.Marshal(config)
	if err != nil {
		return nil, fmt.Errorf("encode jcode config: %w", err)
	}

	return content, nil
}
