package cli

import (
	"github.com/jymchng/remote-subagent-plugin/internal/config"
)

// loadSettings reads RSAP_HOME/config.toml and the environment (PRD-16 P16-R4). On an error the
// settings are still usable (defaults where the file was wrong); `serve`, `up` and `config` stop
// on the error, other commands go on with what loaded.
func loadSettings() (*config.Settings, error) { return config.Load(Home()) }

// setting is the value in force of one "section.key" setting, as text.
func setting(name string) string {
	s, _ := loadSettings()
	return s.String(name)
}

// claudeBin is claude.bin (RSAP_CLAUDE_BIN, RSAP_CLAUDE), default "claude".
func claudeBin() string { return setting("claude.bin") }
