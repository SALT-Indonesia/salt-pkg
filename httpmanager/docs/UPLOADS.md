# File Uploads and Static Files

This document covers file upload handling and static file serving.

## File Upload Handling

The module provides support for handling file uploads via multipart form data.

**Uploads are fail-closed since v0.17.0**: a request carrying files is rejected with 400 `UPLOAD_POLICY_001` unless the handler has an upload policy configured via `WithUploadPolicy`. See [Upload Security Policy](#upload-security-policy) below.

```go
// Create an upload handler with an upload policy
uploadHandler := httpmanager.NewUploadHandler(
    http.MethodPost,
    "./uploads", // Directory where files will be saved
    func(ctx context.Context, files map[string][]*httpmanager.UploadedFile, form map[string][]string) (interface{}, error) {
        // Process uploaded files
        for fieldName, uploadedFiles := range files {
            for _, file := range uploadedFiles {
                // Access file metadata
                fmt.Printf("Field: %s, ClientFile: %s, StoredFile: %s, Size: %d, Type: %s, Saved at: %s\n",
                    fieldName, file.ClientFilename, file.Filename, file.Size, file.ContentType, file.SavedPath)
            }
        }

        // Access form values
        name := httpmanager.GetFormValue(form, "name")

        // Return a response
        return map[string]string{
            "status": "success",
            "message": "Files uploaded successfully",
        }, nil
    },
).WithUploadPolicy(httpmanager.UploadPolicy{
    AllowedExtensions:   []string{".jpg", ".png", ".pdf"},
    AllowedContentTypes: []string{"image/jpeg", "image/png", "application/pdf"},
    FilenameStrategy:    httpmanager.FilenameStrategySanitized,
})

// Optionally set maximum file size (default is 10MB)
uploadHandler.WithMaxFileSize(20 << 20) // 20MB

// Add middleware if needed
uploadHandler.Use(authMiddleware)

// Register the handler
server.Handle("/upload", uploadHandler.WithMiddleware())
```

### Upload Security Policy

`WithUploadPolicy` opts a handler in to accepting files. The policy controls what is accepted:

```go
type UploadPolicy struct {
    AllowedExtensions     []string        // e.g. []string{".jpg", ".png"} — normalized to lowercase
    AllowedContentTypes   []string        // exact ("image/png") or prefix rules ("image/")
    MaxFileCount          int             // 0 = unlimited
    FilenameStrategy      FilenameStrategy
    TrustClientContentType bool           // default false
}
```

Behavior:

- **Fail-closed default**: no policy set (or empty allowlists) → every file is rejected. Form-only requests still work.
- **Content type is sniffed** from the file content (`http.DetectContentType` on the first 512 bytes), not taken from the client-declared header. `UploadedFile.ContentType` reports the sniffed value.
- **Extension allowlist**: the stored extension must be allowed. Files without an extension get one derived from the sniffed type (unknown types are rejected).
- **Safe filenames**: files are stored as `<unixnano><ext>` (`FilenameStrategyGenerated`, default) or `<unixnano>_<sanitized>` with only `[a-z0-9._-]` (`FilenameStrategySanitized`). The client-supplied name never names a file on disk; `UploadedFile.ClientFilename` carries the sanitized display name.
- **`TrustClientContentType`**: opt-in escape hatch for types the sniffer cannot distinguish (svg/json sniff as `text/plain`). When true, a file passes the content check if either the sniffed or the client-declared type matches.
- **`MaxFileCount`**: rejects requests carrying more files than allowed before anything is written; files saved earlier in a partially-rejected request are cleaned up.
- **Extensions are fully caller-defined**: `AllowedExtensions` accepts any extension — including ones the library has no special knowledge of (`.xlsx`, `.docx`, `.csv`, proprietary formats). Nothing in the library restricts the values you may allow; the decision always belongs to your policy.
- Rejections return a structured 400 JSON body:

```json
{
  "code": "UPLOAD_POLICY_002",
  "message": "file extension \".exe\" is not allowed",
  "field": "file"
}
```

Rejection codes:

| Code | Meaning |
|------|---------|
| `UPLOAD_POLICY_001` | No upload policy configured (fail-closed default) |
| `UPLOAD_POLICY_002` | File extension not allowed |
| `UPLOAD_POLICY_003` | Sniffed content type not allowed |
| `UPLOAD_POLICY_004` | Too many files in one request |
| `UPLOAD_POLICY_005` | Client filename empty or unsanitizable (sanitized strategy) |

**Migration from ≤ v0.16.x**: add `.WithUploadPolicy(httpmanager.UploadPolicy{...})` to every `NewUploadHandler` chain that should accept files. Handlers that only read form fields need no policy. Consumers pinned to v0.16.x are unaffected until they upgrade.

### What the content sniffer returns (avoid guessing your allowlist)

`AllowedContentTypes` is matched against the value **sniffed from the file content** (`http.DetectContentType`), not the MIME type you might expect from the file's purpose. Several common formats sniff as something other than their "official" MIME type — use this table instead of guessing:

| File you want to accept | Sniffed content type (set this in `AllowedContentTypes`) |
|---|---|
| `.jpg` / `.jpeg` (real JPEG data) | `image/jpeg` |
| `.png` (real PNG data) | `image/png` |
| `.gif` (real GIF data) | `image/gif` |
| `.pdf` | `application/pdf` |
| `.txt` and other plain text | `text/plain` (the policy strips the `; charset=utf-8` suffix when matching) |
| `.zip` | `application/zip` |
| `.xlsx`, `.docx`, `.pptx` (all OOXML formats) | **`application/zip`** — OOXML files are ZIP packages, so the sniffer cannot tell them apart |
| `.gz` | `application/x-gzip` |
| `.svg`, `.json`, `.xml`, `.csv` | **`text/plain`** — the sniffer sees plain text, not the specific format |
| `.webp` (real WebP data) | `image/webp` |
| Unknown binary content | `application/octet-stream` |

Two consequences worth knowing:

1. **For OOXML formats, the extension is the discriminator.** Since `.xlsx`, `.docx`, `.pptx`, and plain `.zip` all sniff as `application/zip`, the extension allowlist is what separates them:

   ```go
   // Accept xlsx only — a plain zip renamed to .xlsx also passes, because
   // its content genuinely is a zip; format-level validation beyond that
   // belongs in your handler callback if you need it.
   WithUploadPolicy(httpmanager.UploadPolicy{
       AllowedExtensions:   []string{".xlsx"},
       AllowedContentTypes: []string{"application/zip"},
   })
   ```

2. **For text-based formats (svg/json/csv), either allow `text/plain`** — the extension allowlist keeps the discrimination (`.csv` allowed, `.html` not) — **or set `TrustClientContentType: true`** if you want the client-declared `image/svg+xml` / `text/csv` header to also satisfy the content check.

When in doubt, check what the sniffer sees for your real files — `UploadedFile.ContentType` after a successful upload, or the rejection message (`UPLOAD_POLICY_003` quotes the sniffed value), tells you exactly what to put in the allowlist.

A prefix rule like `"image/"` matches every type in that family (e.g. `image/jpeg`, `image/png`, `image/webp`) without enumerating them.

### Setting the policy from your service's configuration

`AllowedExtensions` and `AllowedContentTypes` are plain slice fields — you can populate them from your service's own config (env vars, config files, secret manager) before startup:

```go
// In the consuming service — the library stays config-free by design.
allowedExt := strings.Split(os.Getenv("APP_ALLOWED_EXTENSIONS"), ",") // ".jpg,.png"
if len(allowedExt) == 0 || allowedExt[0] == "" {
    log.Fatal("APP_ALLOWED_EXTENSIONS must be set") // fail fast and loudly, don't silently allow nothing
}

handler := httpmanager.NewUploadHandler(http.MethodPost, "./uploads", fn).
    WithUploadPolicy(httpmanager.UploadPolicy{
        AllowedExtensions: allowedExt,
        // ...
    })
```

The policy is fixed once the handler is built (changes to config require a restart — the safe behavior for upload security), and values are normalized for you (`.JPG` and `jpg` both become `.jpg`).

### Files without an extension

When the client filename carries no extension (e.g. `filename="report"`), the library derives one from the sniffed content type. Derivation only covers common types (`image/jpeg` → `.jpg`, `text/plain` → `.txt`, `application/pdf` → `.pdf`, `application/zip` → `.zip`, and similar); a file whose type cannot be mapped is rejected (`UPLOAD_POLICY_002`). Clients should send proper extensions — files that do always skip derivation and are validated directly against your allowlist.

### UploadedFile Structure

The `UploadedFile` struct provides metadata about uploaded files:

```go
type UploadedFile struct {
	Filename       string // Stored (on-disk) filename — generated or sanitized, never the raw client name
	ClientFilename string // Sanitized client-declared name, safe for display
	Size           int64  // File size in bytes
	ContentType    string // Sniffed MIME type (from file content, not the client header)
	SavedPath      string // Path where the file was saved
}
```

### Form Value Helper Functions

The module provides helper functions for accessing form values:

```go
// Get first value for a form field
name := httpmanager.GetFormValue(form, "name")

// Get all values for a form field (for multi-value fields)
tags := httpmanager.GetFormValues(form, "tags")
```

| Function | Description |
|----------|-------------|
| `GetFormValue(form, key)` | Returns the first value for the key, or empty string if not found |
| `GetFormValues(form, key)` | Returns all values for the key, or nil if not found |

### HTML Form Example

Here's an example HTML form that works with the upload handler:

```html
<form action="/upload" method="post" enctype="multipart/form-data">
    <input type="text" name="name" placeholder="Your name">
    <input type="file" name="files" multiple>
    <input type="file" name="avatar">
    <button type="submit">Upload</button>
</form>
```

### Error Handling with ResponseError

The `UploadHandler` supports `ResponseError[T]` for custom error responses, allowing you to return structured JSON errors with appropriate HTTP status codes:

```go
// Define your error response format
type ErrorResponse struct {
    Code    string      `json:"code"`
    Message string      `json:"message"`
    Data    interface{} `json:"data,omitempty"`
}

// Create an upload handler with validation and custom error responses
uploadHandler := httpmanager.NewUploadHandler(
    http.MethodPost,
    "./uploads",
    func(ctx context.Context, files map[string][]*httpmanager.UploadedFile, form map[string][]string) (interface{}, error) {
        // Validate required form fields
        title := httpmanager.GetFormValue(form, "title")
        if title == "" {
            return nil, &httpmanager.ResponseError[ErrorResponse]{
                Err:        fmt.Errorf("title is required"),
                StatusCode: http.StatusBadRequest,
                Body: ErrorResponse{
                    Code:    "UPLOAD_VAL_001",
                    Message: "Title field is required",
                    Data:    nil,
                },
            }
        }

        // Validate that at least one file is uploaded
        if len(files) == 0 {
            return nil, &httpmanager.ResponseError[ErrorResponse]{
                Err:        fmt.Errorf("no files uploaded"),
                StatusCode: http.StatusBadRequest,
                Body: ErrorResponse{
                    Code:    "UPLOAD_VAL_002",
                    Message: "At least one file must be uploaded",
                    Data:    nil,
                },
            }
        }

        // Return success response
        return map[string]string{
            "status":  "success",
            "message": "Files uploaded successfully",
        }, nil
    },
)

server.Handle("/upload", uploadHandler)
```

### Upload Error Response Examples

**Missing required field (400):**
```bash
curl -X POST http://localhost:8080/upload \
  -F "file=@image.jpg" \
  -F "description=test"
```

Response:
```json
{
  "code": "UPLOAD_VAL_001",
  "message": "Title field is required"
}
```

**No file uploaded (400):**
```bash
curl -X POST http://localhost:8080/upload \
  -F "title=My Document" \
  -F "description=test"
```

Response:
```json
{
  "code": "UPLOAD_VAL_002",
  "message": "At least one file must be uploaded"
}
```

## Static File Serving

The module provides support for serving static files, particularly images, with appropriate content types:

```go
// Create a static file handler
staticHandler := httpmanager.NewStaticHandler(
    http.MethodGet,
    "./static", // Directory containing static files
)

// Add middleware if needed
staticHandler.Use(cacheMiddleware)

// Register the handler
server.Handle("/images/", staticHandler.WithMiddleware())
```

The static handler automatically:
- Serves files from the specified directory
- Sets appropriate content type headers based on file extensions
- Applies cache control headers for better performance
- Prevents directory traversal attacks
- Handles common image formats (JPEG, PNG, GIF, SVG, WebP, etc.)

### Accessing Static Files

Once the static handler is registered, files can be accessed via URLs like:

```
https://yourserver.com/images/logo.png
https://yourserver.com/images/photos/vacation.jpg
```

The handler maps these URLs to files in the static directory:

```
./static/logo.png
./static/photos/vacation.jpg
```

### Supported Image Formats

The static handler supports the following image formats with appropriate content types:

| Extension   | Content Type  |
|-------------|---------------|
| .jpg, .jpeg | image/jpeg    |
| .png        | image/png     |
| .gif        | image/gif     |
| .svg        | image/svg+xml |
| .webp       | image/webp    |
| .ico        | image/x-icon  |
| .bmp        | image/bmp     |
| .tiff, .tif | image/tiff    |
