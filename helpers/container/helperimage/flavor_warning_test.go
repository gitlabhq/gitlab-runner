//go:build !integration

package helperimage

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestFlavorWarning(t *testing.T) {
	tests := map[string]struct {
		cfg         Config
		wantWarning bool
	}{
		"alpine3.21":    {cfg: Config{OSType: OSTypeLinux, Flavor: "alpine3.21"}, wantWarning: true},
		"empty":         {cfg: Config{OSType: OSTypeLinux, Flavor: ""}, wantWarning: false},
		"alpine":        {cfg: Config{OSType: OSTypeLinux, Flavor: "alpine"}, wantWarning: false},
		"alpine-latest": {cfg: Config{OSType: OSTypeLinux, Flavor: "alpine-latest"}, wantWarning: false},
		"alpine-edge":   {cfg: Config{OSType: OSTypeLinux, Flavor: "alpine-edge"}, wantWarning: false},
		"ubuntu":        {cfg: Config{OSType: OSTypeLinux, Flavor: "ubuntu"}, wantWarning: false},
		"ubi-fips":      {cfg: Config{OSType: OSTypeLinux, Flavor: "ubi-fips"}, wantWarning: false},
		"alpine3.21 with helper image set": {
			cfg:         Config{OSType: OSTypeLinux, Flavor: "alpine3.21", HelperImageOverridden: true},
			wantWarning: false,
		},
		"alpine3.21 on Windows": {
			cfg:         Config{OSType: OSTypeWindows, Flavor: "alpine3.21"},
			wantWarning: false,
		},
		"alpine3.21 on FreeBSD": {
			cfg:         Config{OSType: OSTypeFreeBSD, Flavor: "alpine3.21"},
			wantWarning: true,
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			warning := FlavorWarning(tc.cfg)
			if !tc.wantWarning {
				assert.Empty(t, warning)
				return
			}

			assert.Contains(t, warning, tc.cfg.Flavor)
			assert.Contains(t, warning, "alpine-latest")
		})
	}
}
