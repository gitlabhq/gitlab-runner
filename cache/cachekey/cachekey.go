package cachekey

import (
	"fmt"
	"regexp"
	"strings"
	"unicode"
)

// normaliser decodes URL-encoded slashes and dots, and converts backslashes to
// forward slashes in a single pass.
var normaliser = strings.NewReplacer(
	"%2f", "/",
	"%2F", "/",
	"%2e", ".",
	"%2E", ".",
	`\`, "/",
)

// hashedObjectName matches the names hashed cache keys are stored under: the SHA256 hex digest, optionally
// prefixed with its first two characters as a shard directory.
var hashedObjectName = regexp.MustCompile(`(?i)^([0-9a-f]{2}/)?[0-9a-f]{64}$`)

// IsHashedObjectName reports whether a cache key has the shape of the name a hashed cache key is stored under:
// `<sha256>` for local archives and unsharded objects, or `<first 2 chars>/<sha256>` for sharded objects. Used
// unhashed, such a key resolves to the cache of whichever key hashes to it. Trailing dots and spaces are ignored on
// every segment, as Windows strips them from path names, and so is case, as local cache directories can be on a
// case-insensitive file system.
//
// The key is matched as given, without decoding or resolving it, so a raw key such as `ab%2f<sha256>` or
// `./<sha256>` does not match. Check the sanitized form of any key that is used unhashed, as that is the form that
// becomes a path.
func IsHashedObjectName(cacheKey string) bool {
	segments := strings.Split(cacheKey, "/")
	for i, segment := range segments {
		segments[i] = strings.TrimRight(segment, ". ")
	}
	return hashedObjectName.MatchString(strings.Join(segments, "/"))
}

// Sanitize validates and normalises a cache key.
// Cache keys may contain path separators. The function:
//   - decodes URL-encoded '/' (%2f) and '.' (%2e) characters
//   - replaces all '\' with '/'
//   - resolves ".." segments within a virtual root, so a key can never
//     escape beyond the root
//   - drops segments made only of dots and whitespace (e.g. "", ".",
//     "...", ".. "), as Windows strips trailing dots and spaces from path
//     names, and such a segment can turn into "." or ".." there or after
//     trimming
//   - strips trailing whitespace from the last segment
//
// The result is a fixpoint: path.Clean and Sanitize return it unchanged.
// Callers check the sanitized key and then use it as a path, so anything
// that changes it afterwards would let a key pass the checks as one name
// and resolve to another.
func Sanitize(cacheKey string) (string, error) {
	if cacheKey == "" {
		return "", nil
	}

	var parts []string
	for segment := range strings.SplitSeq(normaliser.Replace(cacheKey), "/") {
		switch {
		case segment == "..":
			if len(parts) > 0 {
				parts = parts[:len(parts)-1]
			}
		case strings.TrimRightFunc(segment, isDotOrSpace) == "":
			// "", "." and dot/space-only segments resolve to nothing.
		default:
			parts = append(parts, segment)
		}
	}

	// The last segment has a non-dot, non-space character, so trimming
	// trailing whitespace can neither empty it nor turn it into "..".
	if n := len(parts); n > 0 {
		parts[n-1] = strings.TrimRightFunc(parts[n-1], unicode.IsSpace)
	}

	key := strings.Join(parts, "/")

	if key == "" {
		return "", fmt.Errorf("cache key %q could not be sanitized", cacheKey)
	}

	return key, nil
}

func isDotOrSpace(r rune) bool {
	return r == '.' || unicode.IsSpace(r)
}
