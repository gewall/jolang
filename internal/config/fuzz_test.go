package config

import (
	"strings"
	"testing"
)

// FuzzParse feeds arbitrary TOML to the parser: it must never panic, and
// anything it accepts must be a valid configuration.
func FuzzParse(f *testing.F) {
	f.Add("data_dir = '/var/lib/jolang'\nmaster_key_file = '/etc/jolang/master.key'\n")
	f.Add("[limits]\nidle_timeout = \"1h\"\n")
	f.Add("region = \"\"\n[s3_api]\nroot_domain = 1\n")
	f.Fuzz(func(t *testing.T, src string) {
		cfg, err := Parse(strings.NewReader(src))
		if err == nil {
			if verr := cfg.Validate(); verr != nil {
				t.Fatalf("Parse accepted an invalid config: %v", verr)
			}
		}
	})
}
