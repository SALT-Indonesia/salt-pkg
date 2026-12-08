package httpmanager

import (
	"fmt"
	"net/http"
	"strings"
	"unicode"
)

// FilenameStrategy controls how the on-disk filename for an uploaded file is produced.
type FilenameStrategy int

const (
	// FilenameStrategyGenerated stores the file under a fully generated name
	// (<unixnano><ext>) and ignores the client-supplied name entirely.
	// This is the zero value and the default.
	FilenameStrategyGenerated FilenameStrategy = iota

	// FilenameStrategySanitized stores the file as <unixnano>_<sanitized>,
	// where the sanitized part is derived from the client-supplied filename
	// with all characters outside [a-z0-9._-] removed.
	FilenameStrategySanitized
)

// UploadPolicy defines what an UploadHandler accepts. It is configured per
// handler via UploadHandler.WithUploadPolicy.
//
// Zero-value semantics: when no policy is set on a handler, all file uploads
// are rejected (fail-closed). A policy with empty AllowedExtensions or
// AllowedContentTypes also rejects every file.
type UploadPolicy struct {
	// AllowedExtensions is the allowlist of file extensions accepted for
	// storage, e.g. []string{".jpg", ".png"}. Values are normalized to
	// lowercase with a leading dot. Empty allowlist rejects all files.
	AllowedExtensions []string

	// AllowedContentTypes is the allowlist of content types the sniffed file
	// content must match, e.g. []string{"image/jpeg", "image/png"} or a
	// prefix rule such as "image/". Empty allowlist rejects all files.
	AllowedContentTypes []string

	// MaxFileCount is the maximum number of files accepted per request.
	// Zero means unlimited.
	MaxFileCount int

	// FilenameStrategy selects how the stored filename is produced.
	// Defaults to FilenameStrategyGenerated.
	FilenameStrategy FilenameStrategy

	// TrustClientContentType relaxes content-type verification for types the
	// content sniffer cannot distinguish (e.g. svg/json sniff as text/plain).
	// When true, a file passes the content-type check if either the sniffed
	// type or the client-declared type matches the allowlist.
	// Default is false: only the sniffed type is considered.
	TrustClientContentType bool
}

// UploadRejection is the JSON body returned when an upload is rejected by policy.
type UploadRejection struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Field   string `json:"field,omitempty"`
}

// Upload policy rejection codes.
const (
	// uploadPolicyErrNotSet is returned when a request carries files but the
	// handler has no upload policy configured (fail-closed default).
	uploadPolicyErrNotSet = "UPLOAD_POLICY_001"

	// uploadPolicyErrExtension is returned when the file extension is not
	// allowed by the policy.
	uploadPolicyErrExtension = "UPLOAD_POLICY_002"

	// uploadPolicyErrContentType is returned when the sniffed content type
	// does not match the policy allowlist.
	uploadPolicyErrContentType = "UPLOAD_POLICY_003"

	// uploadPolicyErrFileCount is returned when the request carries more
	// files than the policy allows.
	uploadPolicyErrFileCount = "UPLOAD_POLICY_004"

	// uploadPolicyErrFilename is returned when the client filename is empty
	// or cannot be sanitized to a safe stored name.
	uploadPolicyErrFilename = "UPLOAD_POLICY_005"
)

// newUploadRejectedError builds the ResponseError returned when policy
// rejects an upload. checkCustomErrorV2 detects ResponseError structs, so
// ServeHTTP serializes this as a 400 with a JSON body.
func newUploadRejectedError(code, field, message string) *ResponseError[UploadRejection] {
	return &ResponseError[UploadRejection]{
		Err:        fmt.Errorf("upload rejected: %s: %s", code, message),
		StatusCode: http.StatusBadRequest,
		Body: UploadRejection{
			Code:    code,
			Message: message,
			Field:   field,
		},
	}
}

// normalizePolicy returns a normalized defensive copy of the policy:
// extensions are lowercased and dot-prefixed, content types are lowercased
// and parameter-suffixed forms stripped. The original policy is not mutated.
func normalizePolicy(p UploadPolicy) UploadPolicy {
	normalized := p
	normalized.AllowedExtensions = nil
	for _, ext := range p.AllowedExtensions {
		ext = strings.ToLower(strings.TrimSpace(ext))
		if ext == "" {
			continue
		}
		if !strings.HasPrefix(ext, ".") {
			ext = "." + ext
		}
		normalized.AllowedExtensions = append(normalized.AllowedExtensions, ext)
	}

	normalized.AllowedContentTypes = nil
	for _, ct := range p.AllowedContentTypes {
		ct = strings.ToLower(strings.TrimSpace(ct))
		if ct == "" {
			continue
		}
		// Accept prefix rules like "image/": keep the trailing slash.
		if !strings.HasSuffix(ct, "/") {
			ct += "/"
		}
		normalized.AllowedContentTypes = append(normalized.AllowedContentTypes, ct)
	}

	return normalized
}

// extensionAllowed reports whether ext (lowercase, dot-prefixed, e.g. ".jpg")
// passes the policy extension allowlist. An empty allowlist rejects all.
func extensionAllowed(ext string, policy *UploadPolicy) bool {
	if policy == nil || len(policy.AllowedExtensions) == 0 {
		return false
	}
	for _, allowed := range policy.AllowedExtensions {
		if ext == allowed {
			return true
		}
	}
	return false
}

// contentTypeAllowed reports whether the given content type passes the
// policy content-type allowlist. A rule ending in "/" (e.g. "image/")
// matches any type with that prefix; other rules match exactly.
// An empty allowlist rejects all.
func contentTypeAllowed(contentType string, policy *UploadPolicy) bool {
	if policy == nil || len(policy.AllowedContentTypes) == 0 {
		return false
	}
	contentType = strings.ToLower(strings.TrimSpace(contentType))
	if idx := strings.Index(contentType, ";"); idx >= 0 {
		contentType = strings.TrimSpace(contentType[:idx])
	}
	if contentType == "" {
		return false
	}
	for _, allowed := range policy.AllowedContentTypes {
		// Exact rule, e.g. "text/plain/": matches "text/plain" exactly, or
		// the same MIME family with a subtype, e.g. "text/plain/xyz" — but
		// never "text/plainx".
		if contentType == strings.TrimSuffix(allowed, "/") || strings.HasPrefix(contentType, allowed) {
			return true
		}
	}
	return false
}

// sanitizeFilename reduces a client-supplied filename to characters in
// [a-z0-9._-]. Runs of consecutive dots and hyphens are collapsed. The
// result is capped at 100 runes. An empty or dot-only result yields "".
func sanitizeFilename(name string) string {
	var b strings.Builder
	lastDot := false
	lastHyphen := false
	count := 0

	for _, r := range name {
		if count >= 100 {
			break
		}
		var out rune
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			out = r
		case r >= 'A' && r <= 'Z':
			out = unicode.ToLower(r)
		case r == '.':
			if lastDot {
				continue // collapse runs of dots
			}
			out = '.'
		case r == '-' || r == '_':
			// Map underscore to hyphen? No: keep both, but collapse runs of
			// hyphens; underscores are allowed as-is.
			if r == '-' && lastHyphen {
				continue
			}
			out = r
		default:
			continue
		}

		if out == '.' {
			lastDot = true
		} else {
			lastDot = false
		}
		if out == '-' {
			lastHyphen = true
		} else {
			lastHyphen = false
		}

		b.WriteRune(out)
		count++
	}

	result := strings.Trim(b.String(), ".")
	return result
}

// extensionForContentType maps a sniffed content type to a default
// extension, used when the client filename carries no extension.
func extensionForContentType(contentType string) string {
	switch contentType {
	case "image/jpeg":
		return ".jpg"
	case "image/png":
		return ".png"
	case "image/gif":
		return ".gif"
	case "image/webp":
		return ".webp"
	case "image/bmp":
		return ".bmp"
	case "image/tiff":
		return ".tiff"
	case "application/pdf":
		return ".pdf"
	case "text/plain; charset=utf-8":
		return ".txt"
	case "text/plain":
		return ".txt"
	case "application/zip":
		return ".zip"
	case "application/x-gzip":
		return ".gz"
	default:
		return ""
	}
}
