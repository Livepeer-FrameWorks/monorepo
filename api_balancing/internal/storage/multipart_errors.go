package storage

import (
	"errors"

	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"
)

// IsNoSuchUpload reports whether the store answered that a multipart upload does not exist, because it was
// completed or aborted. It matches the typed error only, never its text.
func IsNoSuchUpload(err error) bool {
	var noSuch *types.NoSuchUpload
	if errors.As(err, &noSuch) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchUpload"
}
