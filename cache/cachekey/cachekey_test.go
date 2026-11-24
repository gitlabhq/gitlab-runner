//go:build !integration

package cachekey

import (
	"fmt"
	"path"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestSanitize(t *testing.T) {
	tests := []struct {
		rawKey      string
		expectedKey string
		wantErr     bool
	}{
		// ── Empty / identity ────────────────────────────────────────
		{rawKey: ""},
		{rawKey: "fallback_key", expectedKey: "fallback_key"},
		{rawKey: "some-job/some-ref", expectedKey: "some-job/some-ref"},

		// ── Trailing whitespace / slashes / backslashes ─────────────
		{rawKey: "fallback_key/", expectedKey: "fallback_key"},
		{rawKey: "fallback_key ", expectedKey: "fallback_key"},
		{rawKey: "fallback_key\\", expectedKey: "fallback_key"},
		{rawKey: "fallback_key/ \\", expectedKey: "fallback_key"},
		{rawKey: "fallback_key/ / \\  \\", expectedKey: "fallback_key"},
		{rawKey: "fallback_key/o", expectedKey: "fallback_key/o"},
		{rawKey: "fallback_key / \\o", expectedKey: "fallback_key /o"},
		{rawKey: "\t foo bar \t\r", expectedKey: "\t foo bar"},
		{rawKey: " foo / bar ", expectedKey: " foo / bar"},
		{rawKey: "foo\r", expectedKey: "foo"},
		{rawKey: "foo\t", expectedKey: "foo"},
		{rawKey: "foo \t \r ", expectedKey: "foo"},

		// ── Completely unsanitisable ────────────────────────────────
		{rawKey: "\\", wantErr: true},
		{rawKey: "\\.", wantErr: true},
		{rawKey: "/", wantErr: true},
		{rawKey: " ", wantErr: true},
		{rawKey: ".", wantErr: true},
		{rawKey: "..", wantErr: true},
		{rawKey: " / ", wantErr: true},
		{rawKey: "//", wantErr: true},
		{rawKey: `//\`, wantErr: true},
		{rawKey: "../.", wantErr: true},
		{rawKey: "foo\\bar\\..\\..", wantErr: true},
		{rawKey: "foo/bar/../..", wantErr: true},
		{rawKey: " \t\r\n", wantErr: true},
		{rawKey: "...", wantErr: true},
		{rawKey: ".../....", wantErr: true},
		{rawKey: ". .", wantErr: true},
		{rawKey: ".. ", wantErr: true},

		// ── URL-encoded slashes (%2f / %2F) ────────────────────────
		{rawKey: "something %2F something", expectedKey: "something / something"},
		{rawKey: "something %2f something", expectedKey: "something / something"},
		{rawKey: "some%2f../job/some/ref/.", expectedKey: "job/some/ref"},

		// ── URL-encoded dots (%2e / %2E) ───────────────────────────
		{rawKey: "%2E", wantErr: true},
		{rawKey: "%2E%2E", wantErr: true},
		{rawKey: "%2E%2E%2E", wantErr: true},
		{rawKey: "%2e", wantErr: true},
		{rawKey: "%2e%2E", wantErr: true},
		{rawKey: ".%2E", wantErr: true},
		{rawKey: "%2e.", wantErr: true},
		{rawKey: "%2E%2e%2E", wantErr: true},

		// %5C is left as-is (literal percent-encoded backslash is fine).
		{rawKey: "%5C", expectedKey: "%5C"},
		{rawKey: "%5c", expectedKey: "%5c"},

		// ── Forward-slash path traversal ────────────────────────────
		{rawKey: "foo/./bar", expectedKey: "foo/bar"},
		{rawKey: "foo/blipp/../bar", expectedKey: "foo/bar"},
		{rawKey: "/foo/bar", expectedKey: "foo/bar"},
		{rawKey: "//foo/bar", expectedKey: "foo/bar"},
		{rawKey: "./foo/bar", expectedKey: "foo/bar"},
		{rawKey: "../foo/bar", expectedKey: "foo/bar"},
		{rawKey: ".../foo/bar", expectedKey: "foo/bar"},
		{rawKey: "foo/bar/..", expectedKey: "foo"},
		{rawKey: "foo/bar/../../../.././blerp", expectedKey: "blerp"},
		{rawKey: "a/b/c/../../d", expectedKey: "a/d"},

		// ── Backslash path traversal ────────────────────────────────
		{rawKey: `job\name/git\ref`, expectedKey: "job/name/git/ref"},
		{rawKey: "foo\\.\\bar", expectedKey: "foo/bar"},
		{rawKey: "foo\\blipp\\..\\bar", expectedKey: "foo/bar"},
		{rawKey: "\\foo\\bar", expectedKey: "foo/bar"},
		{rawKey: "\\\\foo\\bar", expectedKey: "foo/bar"},
		{rawKey: ".\\foo\\bar", expectedKey: "foo/bar"},
		{rawKey: "..\\foo\\bar", expectedKey: "foo/bar"},
		{rawKey: "...\\foo\\bar", expectedKey: "foo/bar"},
		{rawKey: "foo\\bar\\..", expectedKey: "foo"},
		{rawKey: "foo\\bar\\..\\..\\..\\..\\.\\blerp", expectedKey: "blerp"},

		// ── Dot/space-only segments ─────────────────────────────────
		// Dropped wherever they are, so trimming cannot turn one into a
		// live "." or ".." after traversals are resolved, and Windows
		// (which strips trailing dots and spaces) cannot either.
		{rawKey: "foo/ /bar", expectedKey: "foo/bar"},
		{rawKey: "foo/.../bar", expectedKey: "foo/bar"},
		{rawKey: "foo/.. /bar", expectedKey: "foo/bar"},
		{rawKey: "foo/. ./bar", expectedKey: "foo/bar"},
		{rawKey: "main-protected/x/.. ", expectedKey: "main-protected/x"},
		{rawKey: "main-protected/x/..  /", expectedKey: "main-protected/x"},
		{rawKey: "main-protected/x/.\t", expectedKey: "main-protected/x"},
		{rawKey: "main-protected/x/..%2e", expectedKey: "main-protected/x"},
		{rawKey: "main-protected/x/.. \\..", expectedKey: "main-protected"},
		{rawKey: "foo./bar. ", expectedKey: "foo./bar."},
		{rawKey: "foo/.bar", expectedKey: "foo/.bar"},
		{rawKey: "foo/..bar", expectedKey: "foo/..bar"},
		{rawKey: "foo/.. bar", expectedKey: "foo/.. bar"},
		{rawKey: "foo/ /", expectedKey: "foo"},
		{rawKey: "foo/ / /", expectedKey: "foo"},
	}

	for i, tt := range tests {
		name := fmt.Sprintf("%d:%q", i, tt.rawKey)
		t.Run(name, func(t *testing.T) {
			actual, err := Sanitize(tt.rawKey)
			if tt.wantErr {
				assert.Error(t, err)
			} else {
				assert.NoError(t, err)
			}
			assert.Equal(t, tt.expectedKey, actual)
		})
	}
}

// TestSanitizeInvariants checks properties that must hold for every sanitised
// key, regardless of input.
func TestSanitizeInvariants(t *testing.T) {
	cases := []string{
		"a", "a/b", "../a", "a/../b", "a/./b",
		"a\\b", `a\..\\b`, "/a/b/", " a ", "...",
		"%2e%2e/%2f", "a/b/c/../../d/e",
		"main-protected/x/.. ", "main-protected/x/..  /", "a/.. /b",
		"a/. ./b", "a/.../b", "a/.\t", "a/..\t\r", "a/ ./..",
		"ab/" + strings.Repeat("0", 64) + "/x/.. ",
	}
	for _, raw := range cases {
		t.Run(raw, func(t *testing.T) {
			key, _ := Sanitize(raw)
			if key == "" {
				return // unsanitisable, nothing to check
			}
			assert.False(t, strings.HasPrefix(key, "/"), "must not start with /")
			assert.False(t, key == ".." || strings.HasPrefix(key, "../"), "must not start with .. segment")
			assert.False(t, strings.Contains(key, `\`), "must not contain backslash")
			assert.False(t, strings.HasSuffix(key, " "), "must not end with space")
			assert.False(t, strings.HasSuffix(key, "/"), "must not end with /")

			// No segment may resolve to "." or "..", here or on Windows,
			// which strips trailing dots and spaces.
			for seg := range strings.SplitSeq(key, "/") {
				assert.NotEmpty(t, strings.TrimRight(seg, ". \t\r\n"), "must not contain dot/space-only segment %q", seg)
			}

			// Callers check the sanitized key and then use it as a path,
			// so neither may change it.
			assert.Equal(t, key, path.Clean(key), "must be unchanged by path.Clean")
			again, err := Sanitize(key)
			assert.NoError(t, err)
			assert.Equal(t, key, again, "must be unchanged by Sanitize")
		})
	}
}

// TestSanitizeIdempotent verifies that sanitising an already-clean key
// returns it unchanged with no error.
func TestSanitizeIdempotent(t *testing.T) {
	inputs := []string{
		"fallback_key",
		"some-job/some-ref",
		"a/b/c",
		"foo./bar.",
		".foo/..bar",
	}
	for _, raw := range inputs {
		t.Run(raw, func(t *testing.T) {
			first, err1 := Sanitize(raw)
			assert.NoError(t, err1)

			second, err2 := Sanitize(first)
			assert.NoError(t, err2)
			assert.Equal(t, first, second, "sanitise should be idempotent")
		})
	}
}

func TestIsHashedObjectName(t *testing.T) {
	hash := strings.Repeat("0123456789abcdef", 4)

	tests := map[string]struct {
		key  string
		want bool
	}{
		"plain key":                  {key: "main-non_protected"},
		"hash":                       {key: hash, want: true},
		"sharded hash":               {key: hash[:2] + "/" + hash, want: true},
		"uppercase sharded hash":     {key: strings.ToUpper(hash[:2] + "/" + hash), want: true},
		"trailing dots and spaces":   {key: hash[:2] + ". /" + hash + ". ", want: true},
		"hash with prefix":           {key: "foo/" + hash},
		"hash with suffix":           {key: hash + "-suffix"},
		"sharded hash with 3 prefix": {key: hash[:3] + "/" + hash},
		"short hash":                 {key: hash[:63]},
		"long hash":                  {key: hash + "0"},
		"non hex":                    {key: strings.Repeat("g", 64)},
	}

	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			assert.Equal(t, tc.want, IsHashedObjectName(tc.key))
		})
	}
}

// FuzzSanitize checks that a sanitized key is a fixpoint: checks run on it
// and it is then used as a path, so nothing may change it afterwards.
func FuzzSanitize(f *testing.F) {
	for _, seed := range []string{
		"main-protected/x/.. ", "a/.. /b", "a/.\t", "%2e%2e%2f", `a\..\b`, "a/ /b", "...",
	} {
		f.Add(seed)
	}

	f.Fuzz(func(t *testing.T, raw string) {
		key, err := Sanitize(raw)
		if err != nil || key == "" {
			return
		}

		assert.Equal(t, key, path.Clean("/" + key)[1:], "must be unchanged by path.Clean")
		again, err := Sanitize(key)
		assert.NoError(t, err)
		assert.Equal(t, key, again, "must be unchanged by Sanitize")
		for seg := range strings.SplitSeq(key, "/") {
			assert.NotEmpty(t, strings.TrimRightFunc(seg, isDotOrSpace), "must not contain dot/space-only segment %q", seg)
		}
	})
}
