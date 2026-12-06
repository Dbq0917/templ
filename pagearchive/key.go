package pagearchive

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/url"
	"path"
	"strings"
)

// CanonicalURL normalizes an article address into the single key used by both
// layers. Scheme and host are lower-cased, the path is cleaned, query
// parameters are sorted and the fragment is dropped. All query parameters are
// retained because article identifiers may live in the query string.
func CanonicalURL(raw string) (string, error) {
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return "", fmt.Errorf("%w: empty URL", ErrInvalidURL)
	}
	parsed, err := url.Parse(raw)
	if err != nil {
		return "", fmt.Errorf("%w: %v", ErrInvalidURL, err)
	}
	if parsed.Scheme == "" || parsed.Host == "" {
		return "", fmt.Errorf("%w: %q must be an absolute address", ErrInvalidURL, raw)
	}
	parsed.Scheme = strings.ToLower(parsed.Scheme)
	parsed.Host = strings.ToLower(parsed.Host)
	if parsed.Path == "" {
		parsed.Path = "/"
	} else {
		parsed.Path = path.Clean(parsed.Path)
	}
	// url.Values.Encode sorts keys and escapes consistently.
	parsed.RawQuery = parsed.Query().Encode()
	parsed.ForceQuery = false
	parsed.Fragment = ""
	parsed.RawFragment = ""
	return parsed.String(), nil
}

// MustCanonicalURL is CanonicalURL but panics on error. It is intended for
// tests and static demo data with known-good addresses.
func MustCanonicalURL(raw string) string {
	key, err := CanonicalURL(raw)
	if err != nil {
		panic(err)
	}
	return key
}

// KeyOf returns the canonical key for rawURL.
func KeyOf(rawURL string) (string, error) {
	return CanonicalURL(rawURL)
}

// RecordFileName returns the stable file name of a canonical page record.
// The hash keeps file names portable across machines and filesystems while
// remaining deterministic, so two machines committing the same key target
// the same file.
func RecordFileName(key string) string {
	sum := sha256.Sum256([]byte(key))
	return "p-" + hex.EncodeToString(sum[:])[:24] + ".json"
}

// ChecksumHTML returns the hex SHA-256 of a page body.
func ChecksumHTML(html string) string {
	sum := sha256.Sum256([]byte(html))
	return hex.EncodeToString(sum[:])
}
