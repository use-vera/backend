// Package uploads lets the app send photos and videos straight to
// Cloudinary without Vera holding the files: the server signs a permission
// for one file it names, then checks the file before anything uses it.
package uploads

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/use-vera/backend/internal/apierr"
	"github.com/use-vera/backend/internal/auth"
	"github.com/use-vera/backend/internal/secure"
	"github.com/use-vera/backend/internal/uploads/uploadsdb"
)

// Purpose says what a file is for. Each has its own folder and rules.
type Purpose string

const (
	PurposePostMedia Purpose = "post_media"
	// Profile pictures and event pictures: the app uses the file's
	// res.cloudinary.com address directly, as avatarUrl or imageUrl.
	PurposeAvatar     Purpose = "avatar"
	PurposeEventImage Purpose = "event_image"
	// A vendor's logo, shop photos and item photos.
	PurposeVendorImage Purpose = "vendor_image"
	// The picture on a banner that promotes an event.
	PurposeAdBanner Purpose = "ad_banner"
)

var pictureFormats = map[string][]string{"image": {"jpg", "jpeg", "png", "webp", "heic"}}

type rules struct {
	folder  string
	formats map[string][]string // by resource type
	// Cloudinary can't refuse a file for its size, so the check happens
	// before the file is used.
	maxBytes map[string]int64
}

var purposes = map[Purpose]rules{
	PurposePostMedia: {
		folder: "vera/posts",
		formats: map[string][]string{
			"image": {"jpg", "jpeg", "png", "webp", "heic"},
			"video": {"mp4", "mov", "webm"},
		},
		maxBytes: map[string]int64{"image": 15 << 20, "video": 100 << 20},
	},
	PurposeAvatar:      {folder: "vera/avatars", formats: pictureFormats, maxBytes: map[string]int64{"image": 10 << 20}},
	PurposeEventImage:  {folder: "vera/events", formats: pictureFormats, maxBytes: map[string]int64{"image": 15 << 20}},
	PurposeAdBanner:    {folder: "vera/banners", formats: pictureFormats, maxBytes: map[string]int64{"image": 10 << 20}},
	PurposeVendorImage: {folder: "vera/vendors", formats: pictureFormats, maxBytes: map[string]int64{"image": 10 << 20}},
}

// signatureLife is how long a permission can be used to send the file.
// Cloudinary accepts a signature for an hour; Vera's is shorter.
const signatureLife = 15 * time.Minute

var (
	errUnavailable = apierr.New(503, "UPLOADS_UNAVAILABLE", "Uploading isn't available right now.")
	errNotFound    = apierr.BadRequest("UPLOAD_NOT_FOUND", "One of those uploads doesn't exist, isn't yours, or was already used.")
	errNotFinished = apierr.BadRequest("UPLOAD_NOT_FINISHED", "One of those files hasn't finished uploading.")
)

type Service struct {
	pool       *pgxpool.Pool
	queries    *uploadsdb.Queries
	cloudinary *Cloudinary
	now        func() time.Time
}

func NewService(pool *pgxpool.Pool, cloudinary *Cloudinary) *Service {
	return &Service{pool: pool, queries: uploadsdb.New(pool), cloudinary: cloudinary, now: time.Now}
}

// Permission is everything the app sends, as form fields, with the file.
type Permission struct {
	UploadID  string            `json:"uploadId"`
	URL       string            `json:"url"`
	Fields    map[string]string `json:"fields"`
	ExpiresAt time.Time         `json:"expiresAt"`
	MaxBytes  int64             `json:"maxBytes"`
}

// Start signs a permission to upload one file of a kind (image or video).
func (s *Service) Start(ctx context.Context, owner auth.Principal, purpose Purpose, kind string) (Permission, error) {
	rule, ok := purposes[purpose]
	if !ok {
		return Permission{}, apierr.BadRequest("VALIDATION_FAILED", "That isn't something files can be uploaded for.").WithDetails(map[string]string{"field": "purpose"})
	}
	formats, ok := rule.formats[kind]
	if !ok {
		return Permission{}, apierr.BadRequest("VALIDATION_FAILED", "kind is image or video.").WithDetails(map[string]string{"field": "kind"})
	}
	if !s.cloudinary.Configured() {
		return Permission{}, errUnavailable
	}
	name, err := secure.NewUUID()
	if err != nil {
		return Permission{}, err
	}
	// The server names the file, so nobody can upload over anyone else's.
	publicID := rule.folder + "/" + owner.UserID + "/" + name
	now := s.now()
	expiresAt := now.Add(signatureLife)
	id, err := s.queries.CreateUpload(ctx, uploadsdb.CreateUploadParams{
		UserID: owner.UserID, Purpose: string(purpose), ResourceType: kind, PublicID: publicID, ExpiresAt: expiresAt,
	})
	if err != nil {
		return Permission{}, err
	}
	signed := map[string]string{
		"public_id":       publicID,
		"allowed_formats": strings.Join(formats, ","),
		// Without this the same signature could replace the file after it
		// was checked.
		"overwrite": "false",
		"timestamp": strconv.FormatInt(now.Unix(), 10),
	}
	fields := map[string]string{"api_key": s.cloudinary.key, "signature": s.cloudinary.sign(signed)}
	for name, value := range signed {
		fields[name] = value
	}
	return Permission{UploadID: id, URL: s.cloudinary.uploadURL(kind), Fields: fields, ExpiresAt: expiresAt, MaxBytes: rule.maxBytes[kind]}, nil
}

// Media is a checked file, ready to show.
type Media struct {
	UploadID   string
	Kind       string
	URL        string
	Format     string
	Bytes      int64
	Width      *int32
	Height     *int32
	DurationMs *int32
}

// Check makes sure each upload is the person's own, unused, for this
// purpose, and that its file is in Cloudinary, of an allowed format and
// within size. It calls Cloudinary, so it runs before any transaction, and
// writes nothing: Claim keeps what it found. The result keeps the order of
// ids.
func (s *Service) Check(ctx context.Context, owner auth.Principal, purpose Purpose, ids []string) ([]Media, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	rule := purposes[purpose]
	rows, err := s.queries.UploadsToUse(ctx, uploadsdb.UploadsToUseParams{Ids: ids, UserID: owner.UserID, Purpose: string(purpose)})
	if err != nil {
		return nil, err
	}
	byID := make(map[string]uploadsdb.UploadsToUseRow, len(rows))
	for _, row := range rows {
		byID[row.ID] = row
	}
	media := make([]Media, 0, len(ids))
	for _, id := range ids {
		row, ok := byID[id]
		if !ok {
			return nil, errNotFound
		}
		checked, err := s.check(ctx, rule, row)
		if err != nil {
			if rejected, ok := apierr.From(err); ok && rejected.Status == http.StatusBadRequest {
				// A file that can't be used is removed, and its permission spent.
				if trashErr := s.queries.TrashUpload(ctx, uploadsdb.TrashUploadParams{ID: row.ID, UserID: owner.UserID}); trashErr != nil {
					return nil, trashErr
				}
			}
			return nil, err
		}
		media = append(media, checked)
	}
	return media, nil
}

func (s *Service) check(ctx context.Context, rule rules, row uploadsdb.UploadsToUseRow) (Media, error) {
	if !s.cloudinary.Configured() {
		return Media{}, errUnavailable
	}
	file, err := s.cloudinary.Lookup(ctx, row.ResourceType, row.PublicID)
	if errors.Is(err, ErrNoFile) {
		return Media{}, errNotFinished
	}
	if err != nil {
		return Media{}, err
	}
	format := strings.ToLower(file.Format)
	limit := rule.maxBytes[row.ResourceType]
	switch {
	case file.ResourceType != row.ResourceType || !slices.Contains(rule.formats[row.ResourceType], format):
		return Media{}, apierr.BadRequest("UPLOAD_REJECTED", "That kind of file can't be posted.")
	case file.Bytes > limit:
		return Media{}, apierr.BadRequest("UPLOAD_TOO_LARGE", fmt.Sprintf("Files can be up to %d MB.", limit>>20))
	case !strings.HasPrefix(file.SecureURL, "https://"):
		return Media{}, fmt.Errorf("uploads: Cloudinary gave a non-https address for %s", row.ID)
	}
	media := Media{UploadID: row.ID, Kind: row.ResourceType, URL: file.SecureURL, Format: format, Bytes: file.Bytes, Width: file.Width, Height: file.Height}
	if file.Duration != nil {
		ms := int32(*file.Duration * 1000) // #nosec G115 -- video lengths are far below the int32 range
		media.DurationMs = &ms
	}
	return media, nil
}

// Claim marks checked uploads used, inside the transaction that uses them,
// and keeps what the check found. If any was used meanwhile (two posts at
// once), it fails.
func (s *Service) Claim(ctx context.Context, tx pgx.Tx, owner auth.Principal, media []Media) error {
	if len(media) == 0 {
		return nil
	}
	type checked struct {
		ID         string `json:"id"`
		SecureURL  string `json:"secure_url"`
		Format     string `json:"format"`
		Bytes      int64  `json:"bytes"`
		Width      *int32 `json:"width"`
		Height     *int32 `json:"height"`
		DurationMs *int32 `json:"duration_ms"`
	}
	rows := make([]checked, 0, len(media))
	for _, m := range media {
		rows = append(rows, checked{ID: m.UploadID, SecureURL: m.URL, Format: m.Format, Bytes: m.Bytes, Width: m.Width, Height: m.Height, DurationMs: m.DurationMs})
	}
	encoded, err := json.Marshal(rows)
	if err != nil {
		return err
	}
	claimed, err := s.queries.WithTx(tx).ClaimUploads(ctx, uploadsdb.ClaimUploadsParams{Checked: encoded, UserID: owner.UserID})
	if err != nil {
		return err
	}
	if int(claimed) != len(media) {
		return errNotFound
	}
	return nil
}

// Cleanup forgets permissions that were never used and puts any file sent
// under them in the trash.
func (s *Service) Cleanup(ctx context.Context) (int, error) {
	n, err := s.queries.DeleteStaleUploads(ctx)
	return int(n), err
}

// EmptyTrash deletes trashed files from Cloudinary: rejected and unused
// uploads, and the files of posts that are gone. A batch that fails is
// tried again next time.
func (s *Service) EmptyTrash(ctx context.Context) (int, error) {
	if !s.cloudinary.Configured() {
		return 0, nil
	}
	deleted := 0
	for _, kind := range []string{"image", "video"} {
		ids, err := s.queries.TrashBatch(ctx, kind)
		if err != nil || len(ids) == 0 {
			if err != nil {
				return deleted, err
			}
			continue
		}
		if err := s.cloudinary.Delete(ctx, kind, ids); err != nil {
			return deleted, err
		}
		if err := s.queries.EmptyTrash(ctx, ids); err != nil {
			return deleted, err
		}
		deleted += len(ids)
	}
	return deleted, nil
}
