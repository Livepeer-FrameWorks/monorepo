package storage

const (
	// MaxSinglePutSize is the largest object a node uploads with one PUT. It stays below the
	// one-request limits of R2 (5 GiB minus 5 MiB) and Hetzner (5 GB).
	MaxSinglePutSize int64 = 4 << 30
	// ServerPartSize is the smallest part of a node's multipart upload.
	ServerPartSize int64 = 64 << 20
	// MaxPartSize is the largest part of a node's multipart upload, below the same limits as MaxSinglePutSize.
	MaxPartSize int64 = 4 << 30
	// MaxServerParts keeps every part URL in one control message: a signed URL is about 1 KB and gRPC
	// accepts 4 MB by default.
	MaxServerParts = 1000
)

// PlanServerMultipart splits an object of size bytes into equal parts, the last one shorter. ok is false
// when size is not positive or needs parts larger than MaxPartSize.
func PlanServerMultipart(size int64) (partSize int64, partCount int, ok bool) {
	if size <= 0 || size > MaxServerParts*MaxPartSize {
		return 0, 0, false
	}
	const mib = int64(1) << 20
	partSize = max(ServerPartSize, (size+MaxServerParts-1)/MaxServerParts)
	partSize = (partSize + mib - 1) / mib * mib
	return partSize, int((size + partSize - 1) / partSize), true
}
