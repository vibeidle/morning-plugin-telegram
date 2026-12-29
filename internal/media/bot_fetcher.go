package media

import (
	"context"
	"fmt"

	"github.com/vibeidle/morning-plugin-telegram/internal/botapi"
	"github.com/vibeidle/morning-plugin-telegram/internal/store"
)

// BotAPIFetcher downloads media via Bot API getFile + downloadFile (<= 20 MiB cap enforced by botapi).
type BotAPIFetcher struct {
	Client *botapi.Client
}

// Fetch resolves file_path via getFile and opens the Bot API file download stream.
func (f *BotAPIFetcher) Fetch(ctx context.Context, asset store.MediaAssetRecord) (FetchResult, error) {
	if f == nil || f.Client == nil {
		return FetchResult{}, fmt.Errorf("media: bot api client is nil")
	}
	if asset.BotFileID == "" {
		return FetchResult{}, &botapi.APIError{
			Kind:        botapi.ErrKindNotFound,
			Description: fmt.Sprintf("media %s has no bot_file_id", asset.FileID),
		}
	}
	fileInfo, err := f.Client.GetFile(ctx, asset.BotFileID)
	if err != nil {
		return FetchResult{}, err
	}
	if fileInfo.FilePath == "" {
		return FetchResult{}, &botapi.APIError{
			Kind:        botapi.ErrKindNotFound,
			Description: "telegram getFile returned empty file_path",
		}
	}
	rc, size, contentType, err := f.Client.DownloadFile(ctx, fileInfo.FilePath)
	if err != nil {
		return FetchResult{}, err
	}
	if size <= 0 {
		size = fileInfo.FileSize
	}
	return FetchResult{
		Body:        rc,
		SizeBytes:   size,
		ContentType: contentType,
	}, nil
}
