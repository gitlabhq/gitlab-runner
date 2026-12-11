package main

import (
	"io"
	"testing"

	"github.com/google/go-cmp/cmp"
)

func TestStripTag(t *testing.T) {
	tests := []struct {
		componentTag string
		indexTag     string
	}{
		{
			componentTag: "alpine-latest-arm64-%",
			indexTag:     "alpine-latest-%",
		},
		{
			componentTag: "arm-%",
			indexTag:     "%",
		},
		{
			componentTag: "riscv64-%-pwsh",
			indexTag:     "%-pwsh",
		},
		{
			componentTag: "concrete-s390x-%",
			indexTag:     "concrete-%",
		},
		{
			componentTag: "alpine-edge-ppc64le-%",
			indexTag:     "alpine-edge-%",
		},
		{
			componentTag: "x86_64-%-nanoserver1809",
			indexTag:     "%-nanoserver1809",
		},
		{
			componentTag: "x86_64-%-servercore21H2",
			indexTag:     "%-servercore21H2",
		},
		{
			componentTag: "arm64-%-servercore24H2",
			indexTag:     "%-servercore24H2",
		},
	}
	for _, tt := range tests {
		t.Run(tt.componentTag, func(t *testing.T) {
			tag, err := stripTag(tt.componentTag)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			if tag != tt.indexTag {
				t.Errorf("stripTag() = %q, want %q", tag, tt.indexTag)
			}
		})
	}
}

func TestCollectIndexes(t *testing.T) {
	tests := []struct {
		name       string
		manifest   Manifest
		wantGroups []ImageIndex
	}{
		{
			// Verifies simple grouping, with special handling for bare "%" tag,
			// which is separated out in order to include the proper windows
			// images if available.
			name: "alpine-latest with multiple architectures",
			manifest: Manifest{
				Default: map[string][]string{
					"alpine-latest-arm64":   {"alpine-latest-arm64-%", "arm64-%"},
					"alpine-latest-arm":     {"alpine-latest-arm-%", "arm-%"},
					"alpine-latest-x86_64":  {"alpine-latest-x86_64-%", "x86_64-%"},
					"alpine-latest-ppc64le": {"alpine-latest-ppc64le-%", "ppc64le-%"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags: []string{"%"},
					Components: []string{
						"alpine-latest-arm",
						"alpine-latest-arm64",
						"alpine-latest-ppc64le",
						"alpine-latest-x86_64",
					},
				},
				{
					Tags: []string{"alpine-latest-%"},
					Components: []string{
						"alpine-latest-arm",
						"alpine-latest-arm64",
						"alpine-latest-ppc64le",
						"alpine-latest-x86_64",
					},
				},
			},
		},
		{
			// Fuller example, including multiple alpine and windows flavors, to
			// test full grouping logic.
			name: "alpine-latest as default with windows",
			manifest: Manifest{
				Default: map[string][]string{
					"alpine-latest-arm64":                {"alpine-latest-arm64-%", "arm64-%"},
					"alpine-latest-arm":                  {"alpine-latest-arm-%", "arm-%"},
					"alpine-latest-x86_64":               {"alpine-latest-x86_64-%", "x86_64-%"},
					"alpine-latest-ppc64le":              {"alpine-latest-ppc64le-%", "ppc64le-%"},
					"alpine-edge-arm64":                  {"alpine-edge-arm64-%"},
					"alpine-edge-arm":                    {"alpine-edge-arm-%"},
					"alpine-edge-x86_64":                 {"alpine-edge-x86_64-%"},
					"alpine-edge-ppc64le":                {"alpine-edge-ppc64le-%"},
					"windows-servercore-ltsc2019-x86_64": {"x86_64-%-servercore1809"},
					"windows-servercore-ltsc2022-x86_64": {"x86_64-%-servercore21H2"},
					"windows-servercore-ltsc2025-arm64":  {"arm64-%-servercore24H2"},
					"windows-servercore-ltsc2025-x86_64": {"x86_64-%-servercore24H2"},
					"windows-nanoserver-ltsc2019-x86_64": {"x86_64-%-nanoserver1809"},
					"windows-nanoserver-ltsc2022-x86_64": {"x86_64-%-nanoserver21H2"},
					"windows-nanoserver-ltsc2025-x86_64": {"x86_64-%-nanoserver24H2"},
				},
			},
			wantGroups: []ImageIndex{
				// Includes only alpine-latest and the appropriate windows images
				{
					Tags: []string{"%"},
					Components: []string{
						"alpine-latest-arm",
						"alpine-latest-arm64",
						"alpine-latest-ppc64le",
						"alpine-latest-x86_64",
						"windows-servercore-ltsc2025-arm64",
						"windows-servercore-ltsc2025-x86_64",
					},
				},
				{
					Tags: []string{"%-nanoserver1809"},
					Components: []string{
						"windows-nanoserver-ltsc2019-x86_64",
					},
				},
				{
					Tags: []string{"%-nanoserver21H2"},
					Components: []string{
						"windows-nanoserver-ltsc2022-x86_64",
					},
				},
				{
					Tags: []string{"%-nanoserver24H2"},
					Components: []string{
						"windows-nanoserver-ltsc2025-x86_64",
					},
				},
				{
					Tags: []string{"%-pwsh"},
					Components: []string{
						"windows-nanoserver-ltsc2025-x86_64",
					},
				},
				{
					Tags: []string{"%-servercore1809"},
					Components: []string{
						"windows-servercore-ltsc2019-x86_64",
					},
				},
				{
					Tags: []string{"%-servercore21H2"},
					Components: []string{
						"windows-servercore-ltsc2022-x86_64",
					},
				},
				{
					Tags: []string{"%-servercore24H2"},
					Components: []string{
						"windows-servercore-ltsc2025-arm64",
						"windows-servercore-ltsc2025-x86_64",
					},
				},
				{
					Tags: []string{"alpine-edge-%"},
					Components: []string{
						"alpine-edge-arm",
						"alpine-edge-arm64",
						"alpine-edge-ppc64le",
						"alpine-edge-x86_64",
					},
				},
				// Only explicit alpine-latest, because the default arch-% has been stripped
				{
					Tags: []string{"alpine-latest-%"},
					Components: []string{
						"alpine-latest-arm",
						"alpine-latest-arm64",
						"alpine-latest-ppc64le",
						"alpine-latest-x86_64",
					},
				},
			},
		},
		{
			// Verifies that multiple tags that _don't_ strip down to just "%" are
			// included in a single ImageIndex
			name: "alpine-latest pwsh variant",
			manifest: Manifest{
				Default: map[string][]string{
					"alpine-latest-x86_64-pwsh": {"alpine-latest-x86_64-%-pwsh", "x86_64-%-pwsh"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags:       []string{"%-pwsh"},
					Components: []string{"alpine-latest-x86_64-pwsh"},
				},
				{
					Tags:       []string{"alpine-latest-%-pwsh"},
					Components: []string{"alpine-latest-x86_64-pwsh"},
				},
			},
		},
		{
			// Verifies handling of the cross-OS pwsh index
			name: "Cross-OS pwsh variant",
			manifest: Manifest{
				Default: map[string][]string{
					"alpine-latest-x86_64-pwsh":          {"alpine-latest-x86_64-%-pwsh", "x86_64-%-pwsh"},
					"windows-nanoserver-ltsc2019-x86_64": {"x86_64-%-nanoserver1809"},
					"windows-nanoserver-ltsc2022-x86_64": {"x86_64-%-nanoserver21H2"},
					"windows-nanoserver-ltsc2025-x86_64": {"x86_64-%-nanoserver24H2"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags: []string{"%-nanoserver1809"},
					Components: []string{
						"windows-nanoserver-ltsc2019-x86_64",
					},
				},
				{
					Tags: []string{"%-nanoserver21H2"},
					Components: []string{
						"windows-nanoserver-ltsc2022-x86_64",
					},
				},
				{
					Tags: []string{"%-nanoserver24H2"},
					Components: []string{
						"windows-nanoserver-ltsc2025-x86_64",
					},
				},
				{
					Tags: []string{"%-pwsh"},
					Components: []string{
						"alpine-latest-x86_64-pwsh",
						"windows-nanoserver-ltsc2025-x86_64",
					},
				},
				{
					Tags:       []string{"alpine-latest-%-pwsh"},
					Components: []string{"alpine-latest-x86_64-pwsh"},
				},
			},
		},
		{
			// Verifies handling for another flavor syntax, ensuring we don't have
			// issues with the flavor including hyphens.
			name: "alpine-edge non-default",
			manifest: Manifest{
				Default: map[string][]string{
					"alpine-edge-arm64":  {"alpine-edge-arm64-%"},
					"alpine-edge-x86_64": {"alpine-edge-x86_64-%"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags:       []string{"alpine-edge-%"},
					Components: []string{"alpine-edge-arm64", "alpine-edge-x86_64"},
				},
			},
		},
		{
			// Verifies handling of nanoserver images. Since the current logic deems
			// nanoserver the pwsh windows variant, this config would also push a
			// "%-pwsh" tag with the newest os.version components.
			name: "windows-nanoserver images",
			manifest: Manifest{
				Default: map[string][]string{
					"windows-nanoserver-ltsc2019-x86_64": {"x86_64-%-nanoserver1809"},
					"windows-nanoserver-ltsc2022-x86_64": {"x86_64-%-nanoserver21H2"},
					"windows-nanoserver-ltsc2025-arm64":  {"arm64-%-nanoserver24H2"},
					"windows-nanoserver-ltsc2025-x86_64": {"x86_64-%-nanoserver24H2"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags:       []string{"%-nanoserver1809"},
					Components: []string{"windows-nanoserver-ltsc2019-x86_64"},
				},
				{
					Tags:       []string{"%-nanoserver21H2"},
					Components: []string{"windows-nanoserver-ltsc2022-x86_64"},
				},
				{
					Tags:       []string{"%-nanoserver24H2"},
					Components: []string{"windows-nanoserver-ltsc2025-arm64", "windows-nanoserver-ltsc2025-x86_64"},
				},
				{
					Tags:       []string{"%-pwsh"},
					Components: []string{"windows-nanoserver-ltsc2025-arm64", "windows-nanoserver-ltsc2025-x86_64"},
				},
			},
		},
		{
			// Verifies handling of servercore images. Since the current logic deems servercore
			// the "default" windows variant, this config would also push a "%" tag with the same
			// components newest os.version components.
			name: "windows-servercore images",
			manifest: Manifest{
				Default: map[string][]string{
					"windows-servercore-ltsc2019-x86_64": {"x86_64-%-servercore1809"},
					"windows-servercore-ltsc2022-x86_64": {"x86_64-%-servercore21H2"},
					"windows-servercore-ltsc2025-arm64":  {"arm64-%-servercore24H2"},
					"windows-servercore-ltsc2025-x86_64": {"x86_64-%-servercore24H2"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags:       []string{"%"},
					Components: []string{"windows-servercore-ltsc2025-arm64", "windows-servercore-ltsc2025-x86_64"},
				},
				{
					Tags:       []string{"%-servercore1809"},
					Components: []string{"windows-servercore-ltsc2019-x86_64"},
				},
				{
					Tags:       []string{"%-servercore21H2"},
					Components: []string{"windows-servercore-ltsc2022-x86_64"},
				},
				{
					Tags:       []string{"%-servercore24H2"},
					Components: []string{"windows-servercore-ltsc2025-arm64", "windows-servercore-ltsc2025-x86_64"},
				},
			},
		},
		{
			// Verifies handling for ubuntu flavors with and without pwsh variant.
			name: "mixed default and non-default in same flavor",
			manifest: Manifest{
				Default: map[string][]string{
					"ubuntu-arm64":      {"ubuntu-arm64-%"},
					"ubuntu-x86_64":     {"ubuntu-x86_64-%"},
					"ubuntu-arm64-pwsh": {"ubuntu-arm64-%-pwsh"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags:       []string{"ubuntu-%"},
					Components: []string{"ubuntu-arm64", "ubuntu-x86_64"},
				},
				{
					Tags:       []string{"ubuntu-%-pwsh"},
					Components: []string{"ubuntu-arm64-pwsh"},
				},
			},
		},
		{
			// Verifies that a component with no tags passing validation is not added
			// to the default tag
			name: "invalid windows tags ignored in cross-os images",
			manifest: Manifest{
				Default: map[string][]string{
					"invalid-servercore": {"x86_64-binary-arm64-os-%-servercore24H2"},
					"valid-servercore":   {"arm64-%-servercore24H2"},
					"invalid-nanoserver": {"x86_64-binary-arm64-os-%-nanoserver24H2"},
					"valid-nanoserver":   {"arm64-%-nanoserver24H2"},
				},
			},
			wantGroups: []ImageIndex{
				{
					Tags:       []string{"%"},
					Components: []string{"valid-servercore"},
				},
				{
					Tags:       []string{"%-nanoserver24H2"},
					Components: []string{"valid-nanoserver"},
				},
				{
					Tags:       []string{"%-pwsh"},
					Components: []string{"valid-nanoserver"},
				},
				{
					Tags:       []string{"%-servercore24H2"},
					Components: []string{"valid-servercore"},
				},
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			gotIndexes := generateIndexes(&tt.manifest, io.Discard)

			if diff := cmp.Diff(tt.wantGroups, gotIndexes); diff != "" {
				t.Errorf("collectIndexes() mismatch (-want +got):\n%s", diff)
			}
		})
	}
}

// Protect against component tags being added to helper-images.json which inadvertently do not
// match the conventions used for generating image indexes for the helper images. If a component
// tag is intentionally added which is expected to be rejected by the validation (and therefore
// not expected to be added to any helper image index), it should be added to acceptedRejects to
// fix this test.
func TestHelperImagesRejectedTags(t *testing.T) {
	m, err := readManifest("helper-images.json", false)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}

	// placeholder for tags we expect to find in helper-images.json that
	// will be rejected, and not added to any helper image index
	var acceptedRejects []string

	_, gotRejects := collectIndexes(&m)
	if diff := cmp.Diff(acceptedRejects, gotRejects); diff != "" {
		t.Errorf("Unexpected error reading helper-images.json (-want +got):\n%s", diff)
	}
}
