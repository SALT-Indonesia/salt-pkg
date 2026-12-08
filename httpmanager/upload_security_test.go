package httpmanager

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Security-focused tests for the upload policy: path traversal, content-type
// spoofing, dangerous extensions, and cleanup on rejection.

func TestUploadSecurity_PathTraversalPOSIX(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
		FilenameStrategy:    FilenameStrategySanitized,
	})

	req := buildMultipartFileRequest(t, "file", "../../etc/passwd", "text/plain", []byte("content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	// The upload itself is fine; the traversal component must be gone.
	assert.Equal(t, http.StatusNoContent, rr.Code)

	// Nothing may be written outside the upload dir.
	assert.NoFileExists(t, filepath.Join(t.TempDir(), "..", "passwd"))
	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	if assert.Len(t, entries, 1) {
		assert.Regexp(t, `^\d+_[a-z0-9._-]+$`, entries[0].Name(), "stored name must be sanitized, got %q", entries[0].Name())
		assert.NotContains(t, entries[0].Name(), "..", "stored name must not contain traversal sequences")
	}
}

func TestUploadSecurity_PathTraversalWindows(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
		FilenameStrategy:    FilenameStrategySanitized,
	})

	// Note: ".ini" is not in the allowlist, so this is rejected on extension
	// too; the traversal component is still stripped by filepath.Base.
	req := buildMultipartFileRequest(t, "file", `..\..\windows\win.ini`, "text/plain", []byte("content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	// Nothing written anywhere.
	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries)

	// Even with a Windows traversal carrying an allowed extension, the
	// sanitized stored name has no separators.
	req2 := buildMultipartFileRequest(t, "file", `..\..\secret.txt`, "text/plain", []byte("content"))
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)
	entries, err = os.ReadDir(tempDir)
	assert.NoError(t, err)
	if assert.Len(t, entries, 1) {
		assert.NotRegexp(t, `[\\/]`, entries[0].Name(), "stored name must not contain path separators")
	}
}

func TestUploadSecurity_SpoofedContentTypePNG(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".png"},
		AllowedContentTypes: []string{"image/png"},
	})

	// Real PNG magic bytes in the content, but declared as jpg with a .png
	// extension: the sniffer is the source of truth, so this passes the
	// content check — the important case is the reverse (below).
	pngHeader := []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A, 0, 0, 0, 0}
	req := buildMultipartFileRequest(t, "file", "real.png", "image/jpeg", append(pngHeader, []byte("rest")...))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)
	assert.Equal(t, http.StatusNoContent, rr.Code, "sniffed png content should pass regardless of declared type")

	// Spoofed: claims image/png, content is plain text.
	req2 := buildMultipartFileRequest(t, "file", "spoof.png", "image/png", []byte("<script>alert(1)</script>"))
	rr2 := httptest.NewRecorder()
	handler.ServeHTTP(rr2, req2)

	assert.Equal(t, http.StatusBadRequest, rr2.Code)
	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr2.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrContentType, rejection.Code)

	// Only the genuine PNG was stored; the spoofed one never touched disk.
	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	if assert.Len(t, entries, 1) {
		assert.True(t, strings.HasSuffix(entries[0].Name(), ".png"), "only the genuine png should be stored")
	}
}

func TestUploadSecurity_DisallowedExtension(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".jpg", ".png"},
		AllowedContentTypes: []string{"image/"},
	})

	req := buildMultipartFileRequest(t, "file", "malware.exe", "application/octet-stream", []byte("MZ\x90\x00"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrExtension, rejection.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries, "rejected file must never touch disk")
}

func TestUploadSecurity_DoubleExtension(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".jpg"},
		AllowedContentTypes: []string{"image/jpeg"},
	})

	// The final extension is what counts: .exe, not .jpg.
	req := buildMultipartFileRequest(t, "file", "photo.jpg.exe", "image/jpeg", []byte("MZ"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrExtension, rejection.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries)
}

func TestUploadSecurity_NoExtensionUnknownContent(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
	})

	// Unknown binary content with no extension: the derived extension is
	// empty, so the extension allowlist rejects it.
	req := buildMultipartFileRequest(t, "file", "noext", "text/plain", []byte{0x00, 0x01, 0x02, 0x03})
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrExtension, rejection.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries)
}

func TestUploadSecurity_EmptyFilename(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
		FilenameStrategy:    FilenameStrategySanitized,
	})

	// A filename that sanitizes to nothing ("..."). Go's multipart parser
	// drops parts with a literally empty filename attribute, so use a
	// dot-only name to exercise the rejection path.
	var body strings.Builder
	body.WriteString("--boundary\r\n")
	body.WriteString("Content-Disposition: form-data; name=\"file\"; filename=\"...\"\r\n")
	body.WriteString("Content-Type: text/plain\r\n\r\n")
	body.WriteString("content\r\n")
	body.WriteString("--boundary--\r\n")

	req := httptest.NewRequest("POST", "/upload", strings.NewReader(body.String()))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	// A dot-only name is rejected: its "extension" ("...") is not in the
	// allowlist, and even a sanitized strategy could not produce a safe name.
	assert.Contains(t, []string{uploadPolicyErrFilename, uploadPolicyErrExtension}, rejection.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries)
}

func TestUploadSecurity_CleanupAfterPartialSave(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
	})

	// First file passes; second file is rejected on content type. The first
	// file must be cleaned up so no partial state remains.
	var body strings.Builder
	body.WriteString("--boundary\r\n")
	body.WriteString("Content-Disposition: form-data; name=\"file\"; filename=\"good.txt\"\r\n")
	body.WriteString("Content-Type: text/plain\r\n\r\n")
	body.WriteString("good content\r\n")
	body.WriteString("--boundary\r\n")
	body.WriteString("Content-Disposition: form-data; name=\"file\"; filename=\"bad.txt\"\r\n")
	body.WriteString("Content-Type: text/plain\r\n\r\n")
	body.Write([]byte{0x00, 0x01, 0x02}) // sniffs as application/octet-stream
	body.WriteString("\r\n--boundary--\r\n")

	req := httptest.NewRequest("POST", "/upload", strings.NewReader(body.String()))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries, "files saved before a rejection must be cleaned up")
}

func TestUploadSecurity_RejectionBodyIsStructuredJSON(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	})

	req := buildMultipartFileRequest(t, "file", "anything.txt", "text/plain", []byte("content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	assert.Equal(t, "application/json", rr.Header().Get("Content-Type"))

	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrNotSet, rejection.Code, rr.Body.String())
	// The no-policy rejection happens at request level, before any field
	// is processed, so no field name is attached.
	assert.Empty(t, rejection.Field)
	assert.NotEmpty(t, rejection.Message)
}

func TestUploadSecurity_NoPolicyDoesNotBlockFormOnlyRequests(t *testing.T) {
	tempDir := t.TempDir()
	formReceived := false
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		formReceived = GetFormValue(form, "name") == "Alice"
		return map[string]string{"status": "success"}, nil
	})

	// No policy, no files: only form fields. Must not be rejected.
	var b strings.Builder
	b.WriteString("--boundary\r\n")
	b.WriteString("Content-Disposition: form-data; name=\"name\"\r\n\r\n")
	b.WriteString("Alice\r\n")
	b.WriteString("--boundary--\r\n")

	req := httptest.NewRequest("POST", "/upload", strings.NewReader(b.String()))
	req.Header.Set("Content-Type", "multipart/form-data; boundary=boundary")
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)
	assert.True(t, formReceived, "form-only requests must work without a policy")
}
