//go:build integration

package testapp

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const fakeCloudinarySecret = "fake-cloudinary-secret"

// FakeCloudinary answers the Admin API's file lookups for files a test
// "uploaded" with Upload.
type FakeCloudinary struct {
	server *httptest.Server
	mu     sync.Mutex
	files  map[string]map[string]any // by "<resource_type>/<public_id>"
	// deleted is every public id the service asked to delete.
	deleted []string
}

// Deleted lists the public ids deleted so far.
func (f *FakeCloudinary) Deleted() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.deleted...)
}

func newFakeCloudinary(t *testing.T) *FakeCloudinary {
	f := &FakeCloudinary{files: map[string]map[string]any{}}
	f.server = httptest.NewServer(http.HandlerFunc(f.serve))
	t.Cleanup(f.server.Close)
	return f
}

func (f *FakeCloudinary) serve(w http.ResponseWriter, r *http.Request) {
	key, secret, ok := r.BasicAuth()
	prefix := "/v1_1/vera-test/resources/"
	if !ok || key != "test-key" || secret != fakeCloudinarySecret {
		http.Error(w, `{"error":{"message":"bad credentials"}}`, http.StatusUnauthorized)
		return
	}
	if r.Method == http.MethodDelete && strings.HasPrefix(r.URL.Path, prefix) {
		resourceType := strings.TrimSuffix(strings.TrimPrefix(r.URL.Path, prefix), "/upload")
		f.mu.Lock()
		for _, id := range r.URL.Query()["public_ids[]"] {
			delete(f.files, resourceType+"/"+id)
			f.deleted = append(f.deleted, id)
		}
		f.mu.Unlock()
		w.Write([]byte(`{"deleted":{}}`))
		return
	}
	if r.Method != http.MethodGet || !strings.HasPrefix(r.URL.Path, prefix) {
		http.NotFound(w, r)
		return
	}
	resourceType, rest, _ := strings.Cut(strings.TrimPrefix(r.URL.Path, prefix), "/")
	publicID := strings.TrimPrefix(rest, "upload/")
	f.mu.Lock()
	file, found := f.files[resourceType+"/"+publicID]
	f.mu.Unlock()
	if !found {
		http.Error(w, `{"error":{"message":"Resource not found"}}`, http.StatusNotFound)
		return
	}
	json.NewEncoder(w).Encode(file)
}

// Upload acts as if the app sent a file under a permission: it lands in
// Cloudinary with the given format and size.
func (f *FakeCloudinary) Upload(permission map[string]any, resourceType, format string, bytes int64) {
	f.UploadSized(permission, resourceType, format, bytes, 1080, 1350)
}

// UploadSized is Upload with the picture's size.
func (f *FakeCloudinary) UploadSized(permission map[string]any, resourceType, format string, bytes int64, width, height int) {
	fields := permission["fields"].(map[string]any)
	publicID := fields["public_id"].(string)
	f.mu.Lock()
	defer f.mu.Unlock()
	f.files[resourceType+"/"+publicID] = map[string]any{
		"public_id": publicID, "resource_type": resourceType, "format": format, "bytes": bytes,
		"width": width, "height": height, "duration": 12.5,
		"secure_url": "https://res.cloudinary.com/vera-test/" + resourceType + "/upload/" + publicID + "." + format,
	}
}
