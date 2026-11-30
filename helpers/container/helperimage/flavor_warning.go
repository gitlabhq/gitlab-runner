package helperimage

// unsupportedFlavors maps a helper image flavor whose base image reached end
// of life to the warning shown when a job uses it.
var unsupportedFlavors = map[string]string{
	"alpine3.21": "The alpine3.21 helper image flavor is no longer published: Alpine 3.21 reached end of life on 2026-11-01. " +
		"Set helper_image_flavor to alpine-latest.",
}

// FlavorWarning returns the warning for a helper image flavor that is not
// supported, or an empty string. The flavor has no effect when a helper image
// is configured or on Windows, so there is no warning then. It is up to the
// caller to print it.
func FlavorWarning(cfg Config) string {
	if cfg.HelperImageOverridden || cfg.OSType == OSTypeWindows {
		return ""
	}

	return unsupportedFlavors[cfg.Flavor]
}
