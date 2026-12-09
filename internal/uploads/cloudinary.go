package uploads

import (
	"context"
	"crypto/sha1" // #nosec G505 -- SHA-1 is the signature Cloudinary documents and checks; it isn't used for anything else
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"
)

// Cloudinary is the part of Cloudinary's API Vera uses, as documented:
// signed direct uploads (POST /v1_1/<cloud>/<resource_type>/upload, every
// field but file, cloud_name, resource_type and api_key signed, sorted,
// joined with "&", the API secret appended, SHA-1), and looking one file up
// (Admin API GET /v1_1/<cloud>/resources/<resource_type>/upload/<public_id>,
// Basic auth with the API key and secret).
type Cloudinary struct {
	cloud, key, secret string
	baseURL            string
	http               *http.Client
}

// ErrNoFile means Cloudinary has no file at that name: the upload never
// happened, or hasn't finished.
var ErrNoFile = errors.New("cloudinary: no such file")

func NewCloudinary(cloud, key, secret, baseURL string) *Cloudinary {
	return &Cloudinary{cloud: cloud, key: key, secret: secret, baseURL: strings.TrimRight(baseURL, "/"), http: &http.Client{Timeout: 10 * time.Second}}
}

// Configured reports whether uploads can be signed at all.
func (c *Cloudinary) Configured() bool {
	return c != nil && c.cloud != "" && c.key != "" && c.secret != ""
}

// sign returns the signature for a set of upload fields.
func (c *Cloudinary) sign(fields map[string]string) string {
	names := make([]string, 0, len(fields))
	for name := range fields {
		names = append(names, name)
	}
	sort.Strings(names)
	pairs := make([]string, 0, len(names))
	for _, name := range names {
		pairs = append(pairs, name+"="+fields[name])
	}
	sum := sha1.Sum([]byte(strings.Join(pairs, "&") + c.secret)) // #nosec G401 -- Cloudinary's documented signature
	return hex.EncodeToString(sum[:])
}

func (c *Cloudinary) uploadURL(resourceType string) string {
	return fmt.Sprintf("%s/v1_1/%s/%s/upload", c.baseURL, url.PathEscape(c.cloud), resourceType)
}

// File is what Cloudinary says about an uploaded file.
type File struct {
	ResourceType string   `json:"resource_type"`
	Format       string   `json:"format"`
	Bytes        int64    `json:"bytes"`
	Width        *int32   `json:"width"`
	Height       *int32   `json:"height"`
	Duration     *float64 `json:"duration"`
	SecureURL    string   `json:"secure_url"`
}

// Lookup asks Cloudinary about one uploaded file.
func (c *Cloudinary) Lookup(ctx context.Context, resourceType, publicID string) (File, error) {
	// The public id has slashes that are part of the path, so it isn't escaped whole.
	parts := strings.Split(publicID, "/")
	for i, part := range parts {
		parts[i] = url.PathEscape(part)
	}
	endpoint := fmt.Sprintf("%s/v1_1/%s/resources/%s/upload/%s", c.baseURL, url.PathEscape(c.cloud), resourceType, strings.Join(parts, "/"))
	request, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return File{}, err
	}
	request.SetBasicAuth(c.key, c.secret)
	response, err := c.http.Do(request)
	if err != nil {
		return File{}, fmt.Errorf("cloudinary: looking up a file: %w", err)
	}
	defer response.Body.Close()
	body, err := io.ReadAll(io.LimitReader(response.Body, 1<<20))
	if err != nil {
		return File{}, err
	}
	switch {
	case response.StatusCode == http.StatusNotFound:
		return File{}, ErrNoFile
	case response.StatusCode != http.StatusOK:
		return File{}, fmt.Errorf("cloudinary: file lookup failed with status %d", response.StatusCode)
	}
	var file File
	if err := json.Unmarshal(body, &file); err != nil {
		return File{}, fmt.Errorf("cloudinary: reading a file lookup: %w", err)
	}
	return file, nil
}

// Delete removes up to 100 uploaded files of one kind (Admin API DELETE
// /v1_1/<cloud>/resources/<resource_type>/upload?public_ids[]=...). Files
// already gone count as deleted.
func (c *Cloudinary) Delete(ctx context.Context, resourceType string, publicIDs []string) error {
	if len(publicIDs) == 0 {
		return nil
	}
	if len(publicIDs) > 100 {
		return fmt.Errorf("cloudinary: deleting %d files at once; the limit is 100", len(publicIDs))
	}
	query := url.Values{}
	for _, id := range publicIDs {
		query.Add("public_ids[]", id)
	}
	endpoint := fmt.Sprintf("%s/v1_1/%s/resources/%s/upload?%s", c.baseURL, url.PathEscape(c.cloud), url.PathEscape(resourceType), query.Encode())
	request, err := http.NewRequestWithContext(ctx, http.MethodDelete, endpoint, nil)
	if err != nil {
		return err
	}
	request.SetBasicAuth(c.key, c.secret)
	response, err := c.http.Do(request)
	if err != nil {
		return fmt.Errorf("cloudinary: deleting files: %w", err)
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 1<<20))
	if response.StatusCode != http.StatusOK {
		return fmt.Errorf("cloudinary: deleting files failed with status %d", response.StatusCode)
	}
	return nil
}
