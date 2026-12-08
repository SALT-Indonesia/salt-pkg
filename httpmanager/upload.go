package httpmanager

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/gorilla/mux"
)

// UploadedFile represents a file that has been uploaded
type UploadedFile struct {
	// Filename is the name of the file on disk (the stored name), not the
	// client-supplied name.
	Filename string
	// ClientFilename is the sanitized basename the client declared for the
	// file. It is safe for display but was never used to name the stored file.
	ClientFilename string
	Size           int64
	// ContentType is the content type detected by sniffing the file content,
	// not the client-declared header value.
	ContentType string
	SavedPath   string
}

// UploadHandler handles file uploads via multipart form data
type UploadHandler struct {
	handlerFunc  func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error)
	method       string
	uploadDir    string
	maxFileSize  int64
	uploadPolicy *UploadPolicy
	middlewares  []mux.MiddlewareFunc
}

// NewUploadHandler creates a new handler for file uploads
func NewUploadHandler(method string, uploadDir string, handlerFunc func(ctx context.Context, files map[string][]*UploadedFile, form map[string][]string) (interface{}, error)) *UploadHandler {
	if handlerFunc == nil {
		panic("handlerFunc cannot be nil")
	}

	// Create an upload directory if it doesn't exist
	if err := os.MkdirAll(uploadDir, 0750); err != nil {
		panic(fmt.Sprintf("failed to create upload directory: %v", err))
	}

	return &UploadHandler{
		handlerFunc: handlerFunc,
		method:      method,
		uploadDir:   uploadDir,
		maxFileSize: 10 << 20, // 10 MB default
		middlewares: []mux.MiddlewareFunc{},
	}
}

// Use adds middleware to the handler
func (h *UploadHandler) Use(middleware ...mux.MiddlewareFunc) *UploadHandler {
	h.middlewares = append(h.middlewares, middleware...)
	return h
}

// WithMiddleware returns an http.Handler with the middleware applied
func (h *UploadHandler) WithMiddleware() http.Handler {
	var handler http.Handler = h

	// Apply all middlewares in reverse order
	for i := len(h.middlewares) - 1; i >= 0; i-- {
		handler = h.middlewares[i](handler)
	}

	return handler
}

// WithMaxFileSize sets the maximum file size allowed for uploads
func (h *UploadHandler) WithMaxFileSize(maxSize int64) *UploadHandler {
	h.maxFileSize = maxSize
	return h
}

// WithUploadPolicy sets the upload policy for this handler. Without a
// policy, all file uploads are rejected (fail-closed). The policy is copied
// and normalized; the caller's slice values are not retained.
func (h *UploadHandler) WithUploadPolicy(policy UploadPolicy) *UploadHandler {
	normalized := normalizePolicy(policy)
	h.uploadPolicy = &normalized
	return h
}

// ServeHTTP processes incoming HTTP requests with multipart form data
func (h *UploadHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if r.Method != h.method {
		http.Error(w, "Method not allowed", http.StatusMethodNotAllowed)
		return
	}

	// Limit the request body size
	r.Body = http.MaxBytesReader(w, r.Body, h.maxFileSize)

	// Parse the multipart form
	if err := r.ParseMultipartForm(h.maxFileSize); err != nil {
		http.Error(w, "Request too large or invalid multipart form", http.StatusBadRequest)
		return
	}

	// Extract path parameters from the request URL
	pathParams := extractPathParams(r)

	// Add path parameters to the context
	ctx := r.Context()
	ctx = context.WithValue(ctx, pathParamsKey, pathParams)

	// Process uploaded files
	files, err := h.processUploadedFiles(r)
	if err != nil {
		// Policy rejections carry a structured ResponseError (4xx + JSON body)
		if isCustomV2, statusCode, body := checkCustomErrorV2(err); isCustomV2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(statusCode)
			encoder := json.NewEncoder(w)
			_ = encoder.Encode(body)
			return
		}

		// Check if the error is a CustomError (deprecated) to use client-provided values
		if detailedErr, ok := IsCustomError(err); ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(detailedErr.StatusCode)
			encoder := json.NewEncoder(w)
			_ = encoder.Encode(map[string]interface{}{
				"code":  detailedErr.Code,
				"title": detailedErr.Title,
				"desc":  detailedErr.Desc,
			})
			return
		}

		// Default error response — do not leak err.Error() to the client
		http.Error(w, "Error processing uploads", http.StatusInternalServerError)
		return
	}

	// Get form values
	formValues := make(map[string][]string)
	for key, values := range r.MultipartForm.Value {
		formValues[key] = values
	}

	// Call the handler function
	resp, err := h.handlerFunc(ctx, files, formValues)
	if err != nil {
		// Check if the error is a ResponseError to use client-provided values
		if isCustomV2, statusCode, body := checkCustomErrorV2(err); isCustomV2 {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(statusCode)
			encoder := json.NewEncoder(w)
			_ = encoder.Encode(body)
			return
		}

		// Check if the error is a CustomError (deprecated) to use client-provided values
		if detailedErr, ok := IsCustomError(err); ok {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(detailedErr.StatusCode)
			encoder := json.NewEncoder(w)
			_ = encoder.Encode(map[string]interface{}{
				"code":  detailedErr.Code,
				"title": detailedErr.Title,
				"desc":  detailedErr.Desc,
			})
			return
		}

		// Default error response
		http.Error(w, "Internal server error", http.StatusInternalServerError)
		return
	}

	// If response is nil, return 204 No Content
	if resp == nil {
		w.WriteHeader(http.StatusNoContent)
		return
	}

	// Return JSON response
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(http.StatusOK)
	encoder := json.NewEncoder(w)
	_ = encoder.Encode(resp)
}

// processUploadedFiles processes all uploaded files from the request
func (h *UploadHandler) processUploadedFiles(r *http.Request) (map[string][]*UploadedFile, error) {
	if r.MultipartForm == nil || r.MultipartForm.File == nil {
		return nil, nil
	}

	// Fail-closed: without a configured policy, reject any request that
	// carries files. Requests with form values only are unaffected.
	totalFiles := 0
	for _, fileHeaders := range r.MultipartForm.File {
		totalFiles += len(fileHeaders)
	}
	if totalFiles == 0 {
		return nil, nil
	}
	if h.uploadPolicy == nil {
		return nil, newUploadRejectedError(uploadPolicyErrNotSet, "", "no upload policy configured: uploads are rejected until WithUploadPolicy is set")
	}
	if h.uploadPolicy.MaxFileCount > 0 && totalFiles > h.uploadPolicy.MaxFileCount {
		return nil, newUploadRejectedError(uploadPolicyErrFileCount, "", fmt.Sprintf("request carries %d files, policy allows at most %d", totalFiles, h.uploadPolicy.MaxFileCount))
	}

	result := make(map[string][]*UploadedFile)

	for fieldName, fileHeaders := range r.MultipartForm.File {
		var files []*UploadedFile

		for _, fileHeader := range fileHeaders {
			uploadedFile, err := h.saveFile(fileHeader, fieldName)
			if err != nil {
				// Clean up any files that were already saved, including
				// files saved earlier for the same field (they are only in
				// the local slice until the field completes).
				for _, file := range files {
					_ = os.Remove(file.SavedPath)
				}
				for _, fileList := range result {
					for _, file := range fileList {
						_ = os.Remove(file.SavedPath)
					}
				}
				return nil, err
			}

			files = append(files, uploadedFile)
		}

		if len(files) > 0 {
			result[fieldName] = files
		}
	}

	return result, nil
}

// GetFormValue retrieves the first value for a form field key.
// Returns empty string if the key doesn't exist or has no values.
func GetFormValue(form map[string][]string, key string) string {
	if values, ok := form[key]; ok && len(values) > 0 {
		return values[0]
	}
	return ""
}

// GetFormValues retrieves all values for a form field key.
// Returns nil if the key doesn't exist.
func GetFormValues(form map[string][]string, key string) []string {
	if values, ok := form[key]; ok {
		return values
	}
	return nil
}

// saveFile validates an uploaded file against the handler's upload policy and,
// if accepted, saves it to disk. All validation happens before the destination
// file is created, so rejected files never touch disk.
func (h *UploadHandler) saveFile(fileHeader *multipart.FileHeader, fieldName string) (*UploadedFile, error) {
	if h.uploadPolicy == nil {
		return nil, newUploadRejectedError(uploadPolicyErrNotSet, fieldName, "no upload policy configured: uploads are rejected until WithUploadPolicy is set")
	}

	file, err := fileHeader.Open()
	if err != nil {
		return nil, errors.New("failed to open uploaded file")
	}
	defer func() {
		_ = file.Close()
	}()

	// Sniff the content type from the first bytes of the file content, not
	// from the client-declared header.
	sniffedContentType, err := sniffContentType(file)
	if err != nil {
		return nil, errors.New("failed to read uploaded file")
	}

	// Validate the extension of the client-supplied basename.
	clientBasename := filepath.Base(fileHeader.Filename)
	ext := strings.ToLower(filepath.Ext(clientBasename))
	if ext == "" {
		// Derive the extension from the sniffed content type when the client
		// filename carries none.
		ext = extensionForContentType(sniffedContentType)
	}
	if !extensionAllowed(ext, h.uploadPolicy) {
		return nil, newUploadRejectedError(uploadPolicyErrExtension, fieldName, fmt.Sprintf("file extension %q is not allowed", ext))
	}

	// Validate the content type. With TrustClientContentType, the
	// client-declared type is also accepted (for types the sniffer cannot
	// distinguish, e.g. svg/json sniffing as text/plain).
	clientContentType := fileHeader.Header.Get("Content-Type")
	typeAllowed := contentTypeAllowed(sniffedContentType, h.uploadPolicy)
	if !typeAllowed && h.uploadPolicy.TrustClientContentType {
		typeAllowed = contentTypeAllowed(clientContentType, h.uploadPolicy)
	}
	if !typeAllowed {
		return nil, newUploadRejectedError(uploadPolicyErrContentType, fieldName, fmt.Sprintf("content type %q is not allowed", sniffedContentType))
	}

	// Compute the sanitized client name (display only; never used for storage).
	clientFilename := sanitizeFilename(clientBasename)

	// Compute the stored filename according to the policy strategy.
	timestamp := time.Now().UnixNano()
	var storedFilename string
	switch h.uploadPolicy.FilenameStrategy {
	case FilenameStrategySanitized:
		if clientFilename == "" {
			return nil, newUploadRejectedError(uploadPolicyErrFilename, fieldName, "client filename is empty or cannot be sanitized")
		}
		storedFilename = fmt.Sprintf("%d_%s", timestamp, clientFilename)
	default: // FilenameStrategyGenerated
		storedFilename = fmt.Sprintf("%d%s", timestamp, ext)
	}
	filePath := filepath.Join(h.uploadDir, storedFilename)

	// Create the destination file
	dst, err := os.Create(filepath.Clean(filePath)) // #nosec G304 - filePath is constructed from uploadDir and a generated/validated name
	if err != nil {
		return nil, errors.New("failed to create destination file")
	}
	defer func() {
		_ = dst.Close()
	}()

	// Copy the uploaded file to the destination file. The file reader was
	// rewound after sniffing.
	if _, err := io.Copy(dst, file); err != nil {
		_ = os.Remove(filePath)
		return nil, errors.New("failed to save uploaded file")
	}

	return &UploadedFile{
		Filename:       storedFilename,
		ClientFilename: clientFilename,
		Size:           fileHeader.Size,
		ContentType:    sniffedContentType,
		SavedPath:      filePath,
	}, nil
}

// sniffContentType reads the first bytes of the file to detect its content
// type via http.DetectContentType, then rewinds the reader so the full
// content can still be copied.
func sniffContentType(file multipart.File) (string, error) {
	buffer := make([]byte, 512)
	n, err := io.ReadFull(file, buffer)
	if err != nil && err != io.ErrUnexpectedEOF && err != io.EOF {
		return "", err
	}
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return "", err
	}
	return http.DetectContentType(buffer[:n]), nil
}
