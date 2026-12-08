package httpmanager

import (
	"bytes"
	"context"
	"encoding/json"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// buildMultipartFileRequest creates a multipart request carrying one file
// with the given field name, filename, declared content type, and content.
func buildMultipartFileRequest(t *testing.T, fieldName, filename, contentType string, content []byte) *http.Request {
	t.Helper()
	var b bytes.Buffer
	writer := multipart.NewWriter(&b)

	if contentType == "" {
		// CreateFormFile declares application/octet-stream by default.
		fileWriter, err := writer.CreateFormFile(fieldName, filename)
		if err != nil {
			t.Fatalf("Failed to create form file: %v", err)
		}
		if _, err := fileWriter.Write(content); err != nil {
			t.Fatalf("Failed to write file content: %v", err)
		}
	} else {
		h := make(map[string][]string)
		h["Content-Disposition"] = []string{
			`form-data; name="` + fieldName + `"; filename="` + filename + `"`,
		}
		h["Content-Type"] = []string{contentType}
		fileWriter, err := writer.CreatePart(h)
		if err != nil {
			t.Fatalf("Failed to create part: %v", err)
		}
		if _, err := fileWriter.Write(content); err != nil {
			t.Fatalf("Failed to write file content: %v", err)
		}
	}

	if err := writer.Close(); err != nil {
		t.Fatalf("Failed to close writer: %v", err)
	}

	req := httptest.NewRequest("POST", "/upload", &b)
	req.Header.Set("Content-Type", writer.FormDataContentType())
	return req
}

func TestWithUploadPolicy_Chaining(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	})

	assert.Nil(t, handler.uploadPolicy, "default policy should be unset (fail-closed)")

	policy := UploadPolicy{
		AllowedExtensions:   []string{"JPG", ".Png"},
		AllowedContentTypes: []string{"Image/JPEG", "image/"},
		MaxFileCount:        3,
	}
	result := handler.WithUploadPolicy(policy)

	assert.Same(t, handler, result, "WithUploadPolicy should return the handler for chaining")
	assert.NotNil(t, handler.uploadPolicy)
	assert.Equal(t, []string{".jpg", ".png"}, handler.uploadPolicy.AllowedExtensions, "extensions should be normalized to lowercase with dot prefix")
	assert.Equal(t, []string{"image/jpeg/", "image/"}, handler.uploadPolicy.AllowedContentTypes, "content types should be normalized to lowercase")

	// The caller's slices must not be retained or mutated.
	assert.Equal(t, []string{"JPG", ".Png"}, policy.AllowedExtensions)
	policy.AllowedExtensions[0] = "mutated"
	assert.Equal(t, []string{".jpg", ".png"}, handler.uploadPolicy.AllowedExtensions, "policy must be a defensive copy")
}

func TestUploadHandler_NoPolicy_FailClosed(t *testing.T) {
	tempDir := t.TempDir()
	handlerFuncCalled := false
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		handlerFuncCalled = true
		return map[string]string{"status": "success"}, nil
	})

	req := buildMultipartFileRequest(t, "file", "test.txt", "text/plain", []byte("test file content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code, "upload without policy should be rejected with 400")

	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrNotSet, rejection.Code)
	assert.NotEmpty(t, rejection.Message)

	assert.False(t, handlerFuncCalled, "handlerFunc must not run when the upload is rejected")
	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries, "no file should be written to disk")
}

func TestUploadHandler_EmptyPolicy_FailClosed(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return map[string]string{"status": "success"}, nil
	}).WithUploadPolicy(UploadPolicy{})

	req := buildMultipartFileRequest(t, "file", "test.txt", "text/plain", []byte("test file content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code, "empty allowlists should reject all files")

	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrExtension, rejection.Code)
}

func TestUploadHandler_Policy_HappyPath(t *testing.T) {
	tempDir := t.TempDir()
	var received map[string][]*UploadedFile
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		received = files
		return map[string]string{"status": "success"}, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
	})

	// Declared content type lies about the content; the sniffer decides.
	req := buildMultipartFileRequest(t, "file", "test.txt", "image/png", []byte("plain text content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusOK, rr.Code)

	fileList := received["file"]
	if assert.Len(t, fileList, 1) {
		uploaded := fileList[0]
		assert.Equal(t, "text/plain; charset=utf-8", uploaded.ContentType, "ContentType should be the sniffed value, not the client header")
		assert.Equal(t, "test.txt", uploaded.ClientFilename)
		assert.Equal(t, filepath.Base(uploaded.SavedPath), uploaded.Filename)
		assert.True(t, strings.HasSuffix(uploaded.Filename, ".txt"))

		content, err := os.ReadFile(uploaded.SavedPath)
		assert.NoError(t, err)
		assert.Equal(t, "plain text content", string(content))
	}
}

func TestUploadHandler_MaxFileCount(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
		MaxFileCount:        1,
	})

	// Two files in the same field.
	var b bytes.Buffer
	writer := multipart.NewWriter(&b)
	for _, name := range []string{"a.txt", "b.txt"} {
		fw, err := writer.CreateFormFile("file", name)
		if err != nil {
			t.Fatalf("Failed to create form file: %v", err)
		}
		if _, err := fw.Write([]byte("content")); err != nil {
			t.Fatalf("Failed to write file content: %v", err)
		}
	}
	if err := writer.Close(); err != nil {
		t.Fatalf("Failed to close writer: %v", err)
	}
	req := httptest.NewRequest("POST", "/upload", &b)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrFileCount, rejection.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries, "no files should be written when the count check fails")
}

func TestUploadHandler_FilenameStrategyGenerated(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
		FilenameStrategy:    FilenameStrategyGenerated,
	})

	req := buildMultipartFileRequest(t, "file", "test.txt", "text/plain", []byte("content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	if assert.Len(t, entries, 1) {
		stored := entries[0].Name()
		// Stored name: <unixnano>.txt — no client-controlled component.
		assert.Regexp(t, `^\d+\.txt$`, stored, "generated name should only contain digits, extension, and dot, got %q", stored)
	}
}

func TestUploadHandler_FilenameStrategySanitized(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
		FilenameStrategy:    FilenameStrategySanitized,
	})

	req := buildMultipartFileRequest(t, "file", "My File!! na-me.txt", "text/plain", []byte("content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	if assert.Len(t, entries, 1) {
		stored := entries[0].Name()
		// The stored name must be prefixed by the timestamp and only contain
		// safe characters after the prefix.
		assert.Regexp(t, `^\d+_[a-z0-9._-]+$`, stored, "sanitized stored name should only contain [a-z0-9._-] after the prefix, got %q", stored)
	}
}

func TestUploadHandler_SniffedContentTypeRejectsSpoofedFile(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".png"},
		AllowedContentTypes: []string{"image/png"},
	})

	// Extension and declared type are PNG, but the content is plain text.
	req := buildMultipartFileRequest(t, "file", "evil.png", "image/png", []byte("this is not a png"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusBadRequest, rr.Code)
	var rejection UploadRejection
	assert.NoError(t, json.Unmarshal(rr.Body.Bytes(), &rejection))
	assert.Equal(t, uploadPolicyErrContentType, rejection.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Empty(t, entries, "rejected file must not be written to disk")
}

func TestUploadHandler_TrustClientContentType(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		// SVG content sniffs as text/plain; TrustClientContentType lets the
		// declared type satisfy the check.
		AllowedExtensions:      []string{".svg"},
		AllowedContentTypes:    []string{"image/svg+xml", "text/plain"},
		TrustClientContentType: true,
	})

	req := buildMultipartFileRequest(t, "file", "icon.svg", "image/svg+xml", []byte("<svg xmlns=\"http://www.w3.org/2000/svg\"></svg>"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNoContent, rr.Code, rr.Body.String())

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	assert.Len(t, entries, 1)
}

func TestUploadHandler_ProcessingErrorNotLeaked(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
	})

	// After construction, point the handler at a path where a file exists
	// where a directory would be needed — os.Create then fails internally.
	blockerPath := filepath.Join(tempDir, "blocker")
	if err := os.WriteFile(blockerPath, []byte("x"), 0o600); err != nil {
		t.Fatalf("Failed to create blocker file: %v", err)
	}
	handler.uploadDir = blockerPath

	req := buildMultipartFileRequest(t, "file", "test.txt", "text/plain", []byte("content"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusInternalServerError, rr.Code)
	body := rr.Body.String()
	assert.Equal(t, "Error processing uploads\n", body, "internal errors must not leak err.Error() to the client")
}

func TestUploadHandler_ExtensionDerivedFromSniffedType(t *testing.T) {
	tempDir := t.TempDir()
	handler := NewUploadHandler("POST", tempDir, func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error) {
		return nil, nil
	}).WithUploadPolicy(UploadPolicy{
		AllowedExtensions:   []string{".txt"},
		AllowedContentTypes: []string{"text/plain"},
	})

	// No extension in the client filename; it should be derived from the
	// sniffed content type (text/plain -> .txt).
	req := buildMultipartFileRequest(t, "file", "noext", "text/plain", []byte("plain text"))
	rr := httptest.NewRecorder()
	handler.ServeHTTP(rr, req)

	assert.Equal(t, http.StatusNoContent, rr.Code)

	entries, err := os.ReadDir(tempDir)
	assert.NoError(t, err)
	if assert.Len(t, entries, 1) {
		assert.True(t, strings.HasSuffix(entries[0].Name(), ".txt"), "stored name should carry the derived extension, got %q", entries[0].Name())
	}
}

func TestNormalizePolicy_ContentTypePrefixRules(t *testing.T) {
	policy := normalizePolicy(UploadPolicy{
		AllowedContentTypes: []string{"image/", "IMAGE/JPEG", "text/plain"},
	})

	assert.Equal(t, []string{"image/", "image/jpeg/", "text/plain/"}, policy.AllowedContentTypes)

	assert.True(t, contentTypeAllowed("image/png", &policy))
	assert.True(t, contentTypeAllowed("image/jpeg", &policy))
	assert.True(t, contentTypeAllowed("text/plain; charset=utf-8", &policy))
	assert.False(t, contentTypeAllowed("application/pdf", &policy))
	assert.False(t, contentTypeAllowed("", &policy))
	assert.False(t, contentTypeAllowed("text/plainx", &policy), "prefix rule must not over-match")

	var nilPolicy *UploadPolicy
	assert.False(t, contentTypeAllowed("image/png", nilPolicy))
	assert.False(t, extensionAllowed(".png", nilPolicy))
}

func TestSanitizeFilename(t *testing.T) {
	t.Run("removes unsafe characters and keeps allowed ones", func(t *testing.T) {
		assert.Equal(t, "myfile.txt", sanitizeFilename("My File!!..txt"))
		assert.Equal(t, "myfile.txt", sanitizeFilename("my file.txt"))
		assert.Equal(t, "my-file.txt", sanitizeFilename("my-file.txt"))
	})
	t.Run("collapses dot runs and trims edge dots", func(t *testing.T) {
		assert.Equal(t, "a.b", sanitizeFilename("...a...b..."))
	})
	t.Run("dot only yields empty", func(t *testing.T) {
		assert.Equal(t, "", sanitizeFilename("..."))
	})
	t.Run("empty yields empty", func(t *testing.T) {
		assert.Equal(t, "", sanitizeFilename(""))
	})
	t.Run("caps length", func(t *testing.T) {
		long := strings.Repeat("a", 300)
		assert.LessOrEqual(t, len(sanitizeFilename(long)), 100)
	})
}
