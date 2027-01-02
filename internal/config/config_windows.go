//go:build windows

package config

import (
	"os"
	"strings"

	"github.com/joho/godotenv"
)

// NOTE: A project .env must not redirect trusted configuration or create
// a startup handoff marker in the process or its descendants.
func LoadProjectEnv() {
	values, err := godotenv.Read()
	if err != nil {
		return
	}
	for name, value := range values {
		if isGlobalOnlyEnv(name) || strings.EqualFold(name, "ANGELA_PSEC_STARTUP") {
			continue
		}
		if _, exists := os.LookupEnv(name); !exists {
			_ = os.Setenv(name, value)
		}
	}
}

// systemConfigPath is empty on Windows: there is no system-wide config.
// loadFromConfigPaths skips paths that do not exist, so no special-case
// handling is needed.
const systemConfigPath = ""
