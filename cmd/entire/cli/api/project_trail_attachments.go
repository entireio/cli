package api

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/entireio/cli/internal/entireclient/httpclient"
)

// ProjectTrailAttachmentURL gets a fresh signed URL without letting the
// authenticated transport follow the redirect, even to the same host.
func (c *Client) ProjectTrailAttachmentURL(ctx context.Context, path string) (string, error) {
	client := *c
	client.httpClient = httpclient.New(httpclient.Options{
		Transport:     c.httpClient.Transport,
		Timeout:       c.httpClient.Timeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	})
	resp, err := client.Get(ctx, path)
	if err != nil {
		return "", fmt.Errorf("request attachment: %w", err)
	}
	defer resp.Body.Close()
	// A redirect body can repeat the signed URL, so never report it as an error.
	if resp.StatusCode >= 300 && resp.StatusCode < 400 {
		// Location resolves a relative target against the request. Its parse
		// error would repeat the target, so it is not reported either.
		location, err := resp.Location()
		if err != nil {
			return "", errors.New("missing or invalid attachment redirect")
		}
		return location.String(), nil
	}
	if err := CheckResponse(resp); err != nil {
		return "", fmt.Errorf("request attachment: %w", err)
	}
	return "", errors.New("missing attachment redirect")
}

// ProjectTrailAttachmentIntent is POST /{host}/{project}/trails/{trail}/attachments:
// it registers an upload and returns where to PUT the bytes.
type ProjectTrailAttachmentIntent struct {
	Filename    string `json:"filename"`
	ContentType string `json:"content_type"`
	Width       int    `json:"width,omitempty"`
	Height      int    `json:"height,omitempty"`
}

// ProjectTrailAttachmentUpload is the registered upload: the attachment's ID
// and a short-lived presigned PUT URL for its bytes.
type ProjectTrailAttachmentUpload struct {
	ID     string `json:"id"`
	Upload struct {
		URL       string    `json:"url"`
		ExpiresAt time.Time `json:"expires_at"`
		MaxBytes  int64     `json:"max_bytes"`
	} `json:"upload"`
}

// ProjectTrailAttachment is one attachment as list and complete return it.
type ProjectTrailAttachment struct {
	ID          string    `json:"id"`
	ProjectID   string    `json:"project_id"`
	TrailID     string    `json:"trail_id"`
	Filename    string    `json:"filename"`
	ContentType string    `json:"content_type"`
	SizeBytes   int64     `json:"size_bytes"`
	IsReady     bool      `json:"is_ready"`
	Kind        string    `json:"kind"`
	CreatedBy   string    `json:"created_by_account_id"`
	CreatedAt   time.Time `json:"created_at"`
	Width       *int      `json:"width"`
	Height      *int      `json:"height"`
}

// ProjectTrailAttachmentList is GET .../attachments.
type ProjectTrailAttachmentList struct {
	Attachments []ProjectTrailAttachment `json:"attachments"`
}

// ProjectTrailAttachmentComplete is POST .../attachments/{id}/complete.
type ProjectTrailAttachmentComplete struct {
	Attachment ProjectTrailAttachment `json:"attachment"`
}
