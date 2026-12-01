//go:build !integration

package helpers

import (
	"maps"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"gocloud.dev/blob/azureblob"
)

func TestLoadEnvFile(t *testing.T) {
	tmpfile, err := os.CreateTemp("", "test.env")
	assert.NoError(t, err)
	defer os.Remove(tmpfile.Name())

	_, err = tmpfile.WriteString("TEST_KEY1=TEST_VALUE1\nTEST_KEY2=TEST_VALUE2")
	assert.NoError(t, err)
	tmpfile.Close()

	tests := map[string]struct {
		envFile     string
		expectError bool
		setup       func()
		check       func(*testing.T)
	}{
		"empty env file": {
			envFile:     "",
			expectError: false,
		},
		"missing env file": {
			envFile:     "non_existent_file.env",
			expectError: true,
		},
		"successful env file load": {
			envFile:     tmpfile.Name(),
			expectError: false,
			check: func(t *testing.T) {
				assert.Equal(t, "TEST_VALUE1", os.Getenv("TEST_KEY1"))
				assert.Equal(t, "TEST_VALUE2", os.Getenv("TEST_KEY2"))
			},
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			if tc.setup != nil {
				tc.setup()
			}

			originalEnv := os.Environ()
			defer func() {
				os.Clearenv()
				for _, envVar := range originalEnv {
					parts := strings.SplitN(envVar, "=", 2)
					os.Setenv(parts[0], parts[1])
				}
			}()

			err := loadEnvFile(tc.envFile)

			if tc.expectError {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}

			if tc.check != nil {
				tc.check(t)
			}
		})
	}
}

func TestLoadEnvFileAllowsAzureStorageDomain(t *testing.T) {
	tests := map[string]struct {
		envFile    string
		processEnv string
		wantURL    string
	}{
		"no domain": {
			envFile: "AZURE_STORAGE_ACCOUNT=account\n",
			wantURL: "https://account.blob.core.windows.net",
		},
		"empty domain": {
			envFile: "AZURE_STORAGE_ACCOUNT=account\nAZURE_STORAGE_DOMAIN=\n",
			wantURL: "https://account.blob.core.windows.net",
		},
		"domain on the driver's list": {
			envFile: "AZURE_STORAGE_ACCOUNT=account\nAZURE_STORAGE_DOMAIN=blob.core.chinacloudapi.cn\n",
			wantURL: "https://account.blob.core.chinacloudapi.cn",
		},
		"custom domain from the env file": {
			envFile: "AZURE_STORAGE_ACCOUNT=account\nAZURE_STORAGE_DOMAIN=z01.blob.storage.azure.net\n",
			wantURL: "https://account.z01.blob.storage.azure.net",
		},
		"custom domain in upper case": {
			envFile: "AZURE_STORAGE_ACCOUNT=account\nAZURE_STORAGE_DOMAIN=Blob.Local.AzureStack.External\n",
			wantURL: "https://account.blob.local.azurestack.external",
		},
		"custom domain from the environment without an env file": {
			processEnv: "blob.local.azurestack.external",
			wantURL:    "https://account.blob.local.azurestack.external",
		},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			allowed := maps.Clone(azureblob.AllowedStorageDomains)
			t.Cleanup(func() { azureblob.AllowedStorageDomains = allowed })

			t.Setenv("AZURE_STORAGE_ACCOUNT", "account")
			t.Setenv("AZURE_STORAGE_DOMAIN", tc.processEnv)

			envFile := ""
			if tc.envFile != "" {
				envFile = filepath.Join(t.TempDir(), "cache.env")
				require.NoError(t, os.WriteFile(envFile, []byte(tc.envFile), 0o600))
			}

			require.NoError(t, loadEnvFile(envFile))

			svcURL, err := azureblob.NewServiceURL(azureblob.NewDefaultServiceURLOptions())
			require.NoError(t, err)
			assert.Equal(t, tc.wantURL, string(svcURL))
		})
	}
}

// Other domains stay blocked.
func TestLoadEnvFileKeepsAzureURLDomainOverridesLimited(t *testing.T) {
	allowed := maps.Clone(azureblob.AllowedStorageDomains)
	t.Cleanup(func() { azureblob.AllowedStorageDomains = allowed })

	t.Setenv("AZURE_STORAGE_ACCOUNT", "account")
	t.Setenv("AZURE_STORAGE_DOMAIN", "z01.blob.storage.azure.net")
	require.NoError(t, loadEnvFile(""))

	_, err := azureblob.NewServiceURL(&azureblob.ServiceURLOptions{AccountName: "account", StorageDomain: "attacker.example.com"})
	assert.EqualError(t, err, `domain "attacker.example.com" not allowed`)
}
