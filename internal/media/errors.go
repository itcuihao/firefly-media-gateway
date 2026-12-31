package media

import "errors"

var (
	ErrNotFound              = errors.New("media asset not found")
	ErrUploadSessionNotFound = errors.New("upload session not found or expired")
	ErrInvalidFileType       = errors.New("invalid file type")
	ErrFileTooLarge          = errors.New("file too large")
	ErrProviderDisabled      = errors.New("provider disabled")
)
