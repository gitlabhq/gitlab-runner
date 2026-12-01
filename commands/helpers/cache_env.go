package helpers

import (
	"fmt"
	"os"
	"strings"

	"github.com/joho/godotenv"
	"gocloud.dev/blob/azureblob"
)

// loadEnvFile loads filename, if set, into the environment and allows the Azure storage domain.
func loadEnvFile(filename string) error {
	if filename != "" {
		env, err := godotenv.Read(filename)
		if err != nil {
			return fmt.Errorf("failed to read env file: %w", err)
		}

		for key, value := range env {
			if err := os.Setenv(key, value); err != nil {
				return fmt.Errorf("failed to set environment variable %s: %w", key, err)
			}
		}
	}

	allowAzureStorageDomain(os.Getenv("AZURE_STORAGE_DOMAIN"))

	return nil
}

// allowAzureStorageDomain adds the configured StorageDomain to azureblob.AllowedStorageDomains.
// Since gocloud.dev v0.48.0, the driver rejects any domain not on that list.
func allowAzureStorageDomain(domain string) {
	domain = strings.ToLower(domain)
	if domain == "" || azureblob.AllowedStorageDomains[domain] {
		return
	}

	azureblob.AllowedStorageDomains[domain] = true
}
