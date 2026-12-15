package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"time"
	"unicode"

	"github.com/spf13/cobra"

	"github.com/entireio/cli/cmd/entire/cli/api"
	"github.com/entireio/cli/cmd/entire/cli/osroot"
	"github.com/entireio/cli/cmd/entire/cli/tuiutil"
	"github.com/entireio/cli/cmd/entire/cli/validation"
	"github.com/entireio/cli/internal/entireclient/httpclient"
)

func newProjectTrailAttachmentDownloadCmd() *cobra.Command {
	var id string
	cmd := &cobra.Command{
		Use:   "download",
		Short: "Download all ready trail attachments or select one with --id",
		Long: `Save ready attachments in the current directory as <attachment-id>-<filename>.
The CLI never overwrites existing files. Use 'entire trail attachment list' to find IDs.`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			cmd.SilenceUsage = true
			id = strings.TrimSpace(id)
			if cmd.Flags().Changed("id") && !looksLikeULID(id) {
				return errors.New("expected an attachment ID from 'entire trail attachment list'")
			}
			target, err := resolveProjectTrail(cmd, trailSubcommandSelector(cmd))
			if err != nil {
				return err
			}
			return downloadTrailAttachments(cmd, target, id)
		},
	}
	cmd.Flags().StringVar(&id, "id", "", "Download only the attachment with this ID")
	return cmd
}

func downloadTrailAttachments(cmd *cobra.Command, target *projectTrailTarget, id string) error {
	collection := target.path() + "/attachments"
	var list api.ProjectTrailAttachmentList
	if _, err := target.Client.ProjectTrailRequest(cmd.Context(), http.MethodGet, collection, nil, nil, &list); err != nil {
		return fmt.Errorf("list attachments: %w", err)
	}
	root, err := osroot.SharedWorkingDirectory()
	if err != nil {
		return fmt.Errorf("open download directory: %w", err)
	}
	var failures []error
	for _, a := range list.Attachments {
		if id != "" && !strings.EqualFold(id, a.ID) {
			continue
		}
		if !a.IsReady {
			if id != "" {
				return errors.New("attachment is not ready")
			}
			fmt.Fprintf(cmd.ErrOrStderr(), "Skipping incomplete attachment %s\n", tuiutil.SanitizeTerminalLabel(a.ID))
			continue
		}
		name, err := downloadTrailAttachment(cmd.Context(), root, target, collection, a)
		if err != nil {
			failures = append(failures, fmt.Errorf("download attachment %s: %w", tuiutil.SanitizeTerminalLabel(a.ID), err))
		} else {
			fmt.Fprintf(cmd.OutOrStdout(), "Downloaded %s\n", tuiutil.SanitizeTerminalLabel(name))
		}
		if cmd.Context().Err() != nil {
			return errors.Join(cmd.Context().Err(), errors.Join(failures...))
		}
		if id != "" {
			return errors.Join(failures...)
		}
	}
	if id != "" {
		return errors.New("attachment not found on this trail")
	}
	if len(list.Attachments) == 0 {
		fmt.Fprintf(cmd.OutOrStdout(), "No attachments on %s\n", target.label())
	}
	return errors.Join(failures...)
}

func downloadTrailAttachment(ctx context.Context, root *os.Root, target *projectTrailTarget, collection string, a api.ProjectTrailAttachment) (string, error) {
	if !looksLikeULID(a.ID) || a.SizeBytes < 0 || a.SizeBytes > trailAttachmentMaxBytes {
		return "", errors.New("invalid attachment ID or size")
	}
	raw, err := target.Client.ProjectTrailAttachmentURL(ctx, collection+"/"+a.ID)
	if err != nil {
		return "", fmt.Errorf("get download URL: %w", err)
	}
	data, err := fetchTrailAttachment(ctx, raw, a.SizeBytes)
	if err != nil {
		return "", err
	}
	name := attachmentDownloadName(a)
	file, err := osroot.OpenFileNoFollow(root, name, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0o600)
	if err != nil {
		return "", fmt.Errorf("create download: %w", err)
	}
	_, writeErr := file.Write(data)
	if err := errors.Join(writeErr, file.Close()); err != nil {
		return "", fmt.Errorf("save download: %w", errors.Join(err, root.Remove(name)))
	}
	return name, nil
}

// Fall back to the validated ID for unsafe or unrepresentable remote names.
func attachmentDownloadName(a api.ProjectTrailAttachment) string {
	name := a.ID + "-" + a.Filename
	if len(name) > 255 || validation.ValidateFileNameComponent(a.Filename) != nil ||
		strings.ContainsAny(a.Filename, `*?"<>|`) || strings.ContainsFunc(a.Filename, func(r rune) bool {
		return unicode.IsControl(r) || unicode.Is(unicode.Bidi_Control, r)
	}) {
		return a.ID
	}
	return name
}

var trailAttachmentDownloadClient = httpclient.New(httpclient.Options{
	Timeout:       5 * time.Minute,
	CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
})

func fetchTrailAttachment(ctx context.Context, raw string, size int64) ([]byte, error) {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || (u.Scheme != schemeHTTPS && (u.Scheme != schemeHTTP || !isLoopbackHost(u.Hostname()))) {
		return nil, errors.New("invalid or insecure attachment download URL")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, raw, nil)
	if err != nil {
		return nil, errors.New("invalid attachment download request")
	}
	// Never print a storage error containing the signed URL.
	resp, err := trailAttachmentDownloadClient.Do(req)
	if err != nil {
		return nil, errors.New("could not reach attachment storage")
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("storage returned HTTP %d", resp.StatusCode)
	}
	data, err := io.ReadAll(io.LimitReader(resp.Body, size+1))
	if err != nil || int64(len(data)) != size {
		return nil, errors.New("could not read the expected attachment size")
	}
	return data, nil
}
