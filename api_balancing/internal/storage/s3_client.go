package storage

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"mime"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	v4 "github.com/aws/aws-sdk-go-v2/aws/signer/v4"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	"github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/Livepeer-FrameWorks/monorepo/pkg/logging"
)

// s3API is the minimal surface of *s3.Client that S3Client depends on.
// Extracting it lets tests inject a fake without an AWS account. The real
// *s3.Client satisfies it; the ListObjectsV2/ListParts methods also satisfy
// the SDK paginator client interfaces. Credentials stay server-side: edge
// nodes only ever receive presigned URLs, never an s3API.
type s3API interface {
	PutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.Options)) (*s3.PutObjectOutput, error)
	DeleteObject(ctx context.Context, params *s3.DeleteObjectInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectOutput, error)
	DeleteObjects(ctx context.Context, params *s3.DeleteObjectsInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
	CopyObject(ctx context.Context, params *s3.CopyObjectInput, optFns ...func(*s3.Options)) (*s3.CopyObjectOutput, error)
	HeadObject(ctx context.Context, params *s3.HeadObjectInput, optFns ...func(*s3.Options)) (*s3.HeadObjectOutput, error)
	ListObjectsV2(ctx context.Context, params *s3.ListObjectsV2Input, optFns ...func(*s3.Options)) (*s3.ListObjectsV2Output, error)
	CreateMultipartUpload(ctx context.Context, params *s3.CreateMultipartUploadInput, optFns ...func(*s3.Options)) (*s3.CreateMultipartUploadOutput, error)
	CompleteMultipartUpload(ctx context.Context, params *s3.CompleteMultipartUploadInput, optFns ...func(*s3.Options)) (*s3.CompleteMultipartUploadOutput, error)
	AbortMultipartUpload(ctx context.Context, params *s3.AbortMultipartUploadInput, optFns ...func(*s3.Options)) (*s3.AbortMultipartUploadOutput, error)
	ListParts(ctx context.Context, params *s3.ListPartsInput, optFns ...func(*s3.Options)) (*s3.ListPartsOutput, error)
	ListMultipartUploads(ctx context.Context, params *s3.ListMultipartUploadsInput, optFns ...func(*s3.Options)) (*s3.ListMultipartUploadsOutput, error)
	ListObjectVersions(ctx context.Context, params *s3.ListObjectVersionsInput, optFns ...func(*s3.Options)) (*s3.ListObjectVersionsOutput, error)
	GetBucketVersioning(ctx context.Context, params *s3.GetBucketVersioningInput, optFns ...func(*s3.Options)) (*s3.GetBucketVersioningOutput, error)
}

// s3Presigner is the minimal presign surface S3Client depends on.
// *s3.PresignClient satisfies it. Kept separate from s3API because the AWS
// SDK presign client is a distinct concrete type with no shared interface.
type s3Presigner interface {
	PresignPutObject(ctx context.Context, params *s3.PutObjectInput, optFns ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
	PresignGetObject(ctx context.Context, params *s3.GetObjectInput, optFns ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
	PresignUploadPart(ctx context.Context, params *s3.UploadPartInput, optFns ...func(*s3.PresignOptions)) (*v4.PresignedHTTPRequest, error)
}

// S3Config holds configuration for the S3 client
type S3Config struct {
	Bucket    string // S3 bucket name
	Prefix    string // Key prefix for all operations
	Region    string // AWS region (default: us-east-1)
	Endpoint  string // Custom endpoint for S3-compatible storage (MinIO, etc.)
	AccessKey string // AWS access key (optional, uses IAM roles if empty)
	SecretKey string // AWS secret key (optional, uses IAM roles if empty)
}

// S3Client provides S3 operations for Foghorn cold storage management
// This client holds credentials and should NEVER be deployed to edge nodes.
// Edge nodes receive presigned URLs instead.
type S3Client struct {
	client        s3API
	presignClient s3Presigner
	config        S3Config
	logger        logging.Logger
}

// NewS3Client creates a new S3 client with the given configuration.
// This should only be called from Foghorn (trusted infrastructure).
func NewS3Client(cfg S3Config, logger logging.Logger) (*S3Client, error) {
	if cfg.Bucket == "" {
		return nil, fmt.Errorf("S3 bucket is required")
	}

	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}

	// Build AWS config options
	var opts []func(*config.LoadOptions) error
	opts = append(opts, config.WithRegion(cfg.Region))

	// Use explicit credentials if provided, otherwise use default credential chain (IAM roles)
	if cfg.AccessKey != "" && cfg.SecretKey != "" {
		opts = append(opts, config.WithCredentialsProvider(
			credentials.NewStaticCredentialsProvider(cfg.AccessKey, cfg.SecretKey, ""),
		))
	}

	awsCfg, err := config.LoadDefaultConfig(context.Background(), opts...)
	if err != nil {
		return nil, fmt.Errorf("failed to load AWS config: %w", err)
	}

	// Create S3 client with optional custom endpoint
	var s3Opts []func(*s3.Options)
	if cfg.Endpoint != "" {
		s3Opts = append(s3Opts, func(o *s3.Options) {
			o.BaseEndpoint = aws.String(cfg.Endpoint)
			o.UsePathStyle = true // Required for MinIO and most S3-compatible storage
			// S3-compatible stores return no checksums; with default validation the SDK
			// logs a skipped-validation warning on every read.
			o.RequestChecksumCalculation = aws.RequestChecksumCalculationWhenRequired
			o.ResponseChecksumValidation = aws.ResponseChecksumValidationWhenRequired
		})
	}

	client := s3.NewFromConfig(awsCfg, s3Opts...)
	presignClient := s3.NewPresignClient(client)

	logger.WithFields(logging.Fields{
		"bucket":   cfg.Bucket,
		"prefix":   cfg.Prefix,
		"region":   cfg.Region,
		"endpoint": cfg.Endpoint,
	}).Info("S3 client initialized (Foghorn - credentials secured)")

	return &S3Client{
		client:        client,
		presignClient: presignClient,
		config:        cfg,
		logger:        logger,
	}, nil
}

// newS3ClientWithAPI builds an S3Client around injected api/presigner seams.
// Test-only constructor: NewS3Client wires the real *s3.Client; this lets unit
// tests exercise request shapes and presigned-URL behavior without AWS.
func newS3ClientWithAPI(cfg S3Config, api s3API, presigner s3Presigner, logger logging.Logger) *S3Client {
	if cfg.Region == "" {
		cfg.Region = "us-east-1"
	}
	return &S3Client{
		client:        api,
		presignClient: presigner,
		config:        cfg,
		logger:        logger,
	}
}

// fullKey returns the full S3 key including prefix
func (c *S3Client) fullKey(key string) string {
	if c.config.Prefix == "" {
		return key
	}
	return strings.TrimSuffix(c.config.Prefix, "/") + "/" + strings.TrimPrefix(key, "/")
}

// BackendDescriptor returns this client's immutable storage-backend identity (bucket, endpoint, region, prefix).
func (c *S3Client) BackendDescriptor() (bucket, endpoint, region, prefix string) {
	return c.config.Bucket, c.config.Endpoint, c.config.Region, c.config.Prefix
}

// GeneratePresignedPUT generates a presigned URL for uploading an object.
// The URL is time-limited and scoped to this specific object.
// Send this URL to Helmsman for secure uploads without exposing credentials.
func (c *S3Client) GeneratePresignedPUT(key string, expiry time.Duration) (string, error) {
	if expiry == 0 {
		expiry = 15 * time.Minute // Default 15 minutes
	}

	fullKey := c.fullKey(key)

	req, err := c.presignClient.PresignPutObject(context.Background(), &s3.PutObjectInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
	}, s3.WithPresignExpires(expiry))
	if err != nil {
		return "", fmt.Errorf("failed to generate presigned PUT URL: %w", err)
	}

	c.logger.WithFields(logging.Fields{
		"bucket": c.config.Bucket,
		"key":    fullKey,
		"expiry": expiry,
	}).Info("Generated presigned PUT URL")

	return req.URL, nil
}

// PutObject uploads bytes directly to S3 using the client's credentials.
// Used by Foghorn-owned writes that don't go through a presigned-PUT
// hand-off. Edge nodes never call this — they use presigned URLs instead
// so credentials stay server-side.
func (c *S3Client) PutObject(ctx context.Context, key string, body []byte, contentType string) error {
	fullKey := c.fullKey(key)
	in := &s3.PutObjectInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
		Body:   bytes.NewReader(body),
	}
	if contentType != "" {
		in.ContentType = aws.String(contentType)
	}
	if _, err := c.client.PutObject(ctx, in); err != nil {
		return fmt.Errorf("put object %s: %w", fullKey, err)
	}
	c.logger.WithFields(logging.Fields{
		"bucket": c.config.Bucket,
		"key":    fullKey,
		"size":   len(body),
	}).Debug("Uploaded object directly")
	return nil
}

// GeneratePresignedGET generates a presigned URL for downloading an object.
// The URL is time-limited and scoped to this specific object.
// Send this URL to Helmsman for secure downloads without exposing credentials.
func (c *S3Client) GeneratePresignedGET(key string, expiry time.Duration) (string, error) {
	if expiry == 0 {
		expiry = 15 * time.Minute // Default 15 minutes
	}

	fullKey := c.fullKey(key)

	req, err := c.presignClient.PresignGetObject(context.Background(), &s3.GetObjectInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
	}, s3.WithPresignExpires(expiry))
	if err != nil {
		return "", fmt.Errorf("failed to generate presigned GET URL: %w", err)
	}

	c.logger.WithFields(logging.Fields{
		"bucket": c.config.Bucket,
		"key":    fullKey,
		"expiry": expiry,
	}).Info("Generated presigned GET URL")

	return req.URL, nil
}

// Delete removes an object from S3 (called from Foghorn, not edge nodes)
func (c *S3Client) Delete(ctx context.Context, key string) error {
	fullKey := c.fullKey(key)

	_, err := c.client.DeleteObject(ctx, &s3.DeleteObjectInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
	})
	if err != nil {
		return fmt.Errorf("failed to delete from S3: %w", err)
	}

	c.logger.WithFields(logging.Fields{
		"bucket": c.config.Bucket,
		"key":    fullKey,
	}).Info("Deleted file from S3")

	return nil
}

// MaxDeleteKeysPerRequest is the S3 multi-object delete limit per request.
const MaxDeleteKeysPerRequest = 1000

// DeleteKeys removes keys with S3 multi-object deletes, at most MaxDeleteKeysPerRequest per request, and returns the
// keys that are not known to be deleted with their error. A key absent from the result is gone: S3 reports a missing
// key as deleted. A failed request fails every key it carried, and an error entry this client cannot map back to a
// requested key fails its whole request, so no key is reported deleted without S3 saying so.
func (c *S3Client) DeleteKeys(ctx context.Context, keys []string) map[string]error {
	failed := make(map[string]error)
	for start := 0; start < len(keys); start += MaxDeleteKeysPerRequest {
		chunk := keys[start:min(start+MaxDeleteKeysPerRequest, len(keys))]
		byFullKey := make(map[string]string, len(chunk))
		objects := make([]types.ObjectIdentifier, 0, len(chunk))
		for _, key := range chunk {
			fullKey := c.fullKey(key)
			byFullKey[fullKey] = key
			objects = append(objects, types.ObjectIdentifier{Key: aws.String(fullKey)})
		}
		out, err := c.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(c.config.Bucket),
			Delete: &types.Delete{Objects: objects, Quiet: aws.Bool(true)},
		})
		if err != nil {
			for _, key := range chunk {
				failed[key] = fmt.Errorf("failed to delete objects: %w", err)
			}
			continue
		}
		chunkFailed := 0
		for _, e := range out.Errors {
			if aws.ToString(e.Code) == "NoSuchKey" {
				continue
			}
			key, ok := byFullKey[aws.ToString(e.Key)]
			if !ok {
				unmapped := fmt.Errorf("delete objects reported an error for unrequested key %q: %s", aws.ToString(e.Key), aws.ToString(e.Message))
				for _, k := range chunk {
					failed[k] = unmapped
				}
				chunkFailed = len(chunk)
				break
			}
			failed[key] = fmt.Errorf("failed to delete from S3: %s: %s", aws.ToString(e.Code), aws.ToString(e.Message))
			chunkFailed++
		}
		c.logger.WithFields(logging.Fields{
			"bucket":    c.config.Bucket,
			"requested": len(chunk),
			"failed":    chunkFailed,
		}).Info("Deleted objects from S3")
	}
	return failed
}

// DeletePrefix removes all objects with the given prefix (for DVR directories)
func (c *S3Client) DeletePrefix(ctx context.Context, prefix string) (int, error) {
	fullPrefix := c.fullKey(prefix)
	deleted := 0

	// List and delete in batches
	paginator := s3.NewListObjectsV2Paginator(c.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(c.config.Bucket),
		Prefix: aws.String(fullPrefix),
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return deleted, fmt.Errorf("failed to list objects: %w", err)
		}

		if len(page.Contents) == 0 {
			continue
		}

		// Build delete request
		objects := make([]types.ObjectIdentifier, len(page.Contents))
		for i, obj := range page.Contents {
			objects[i] = types.ObjectIdentifier{Key: obj.Key}
		}

		out, err := c.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(c.config.Bucket),
			Delete: &types.Delete{Objects: objects},
		})
		if err != nil {
			return deleted, fmt.Errorf("failed to delete objects: %w", err)
		}

		// S3 answers the batch with success and lists the objects it kept inside.
		deleted += len(objects) - len(out.Errors)
		if len(out.Errors) > 0 {
			kept := out.Errors[0]
			return deleted, fmt.Errorf("failed to delete %d of %d objects, first %s: %s: %s", len(out.Errors), len(objects),
				aws.ToString(kept.Key), aws.ToString(kept.Code), aws.ToString(kept.Message))
		}
	}

	c.logger.WithFields(logging.Fields{
		"bucket":  c.config.Bucket,
		"prefix":  fullPrefix,
		"deleted": deleted,
	}).Info("Deleted objects from S3")

	return deleted, nil
}

// Exists checks if an object exists in S3
func (c *S3Client) Exists(ctx context.Context, key string) (bool, error) {
	fullKey := c.fullKey(key)

	_, err := c.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
	})
	if err != nil {
		// Check if it's a "not found" error
		if isNotFoundError(err) {
			return false, nil
		}
		return false, fmt.Errorf("failed to check object existence: %w", err)
	}

	return true, nil
}

// HeadObjectInfo returns existence, size, and the object's ETag in a single HEAD. The ETag pins the exact
// bytes so a subsequent conditional promotion (PromoteObject) fails if the object was overwritten.
func (c *S3Client) HeadObjectInfo(ctx context.Context, key string) (bool, int64, string, error) {
	fullKey := c.fullKey(key)
	resp, err := c.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
	})
	if err != nil {
		if isNotFoundError(err) {
			return false, 0, "", nil
		}
		return false, 0, "", fmt.Errorf("failed to head object: %w", err)
	}
	var size int64
	if resp.ContentLength != nil {
		size = *resp.ContentLength
	}
	etag := ""
	if resp.ETag != nil {
		etag = *resp.ETag
	}
	return true, size, etag, nil
}

// PromoteObject copies srcKey to dstKey CONDITIONALLY on the source ETag (x-amz-copy-source-if-match), so a
// concurrent overwrite of the staging object between verification and promotion fails the copy instead of
// producing corrupt/unbilled bytes at the destination. dstKey is a FRESH, attempt-versioned CANDIDATE key
// (control.FreezePublish{,Dtsh}Key), never a fixed served address — it becomes the active object only when the
// caller's guarded CAS flips active_object_key to it, so this copy can never overwrite live bytes. It does NOT
// delete the staging source: staging is kept until the caller's DURABLE commit succeeds (then DeleteStaging),
// so a crash/DB-failure after the copy but before commit leaves the exact staging bytes for an idempotent
// retry. The copy itself is idempotent (same bytes → same candidate object). ifMatchETag is REQUIRED — an
// empty ETag would silently degrade the conditional copy to an unconditional one, so it is rejected. It returns
// the destination object's ETag as the provider reported it in the copy result, or "" when the provider omitted it.
func (c *S3Client) PromoteObject(ctx context.Context, srcKey, dstKey, ifMatchETag string) (string, error) {
	if strings.TrimSpace(ifMatchETag) == "" {
		return "", fmt.Errorf("promote staging object: refusing an unconditional copy (empty source ETag)")
	}
	srcFull := c.fullKey(srcKey)
	dstFull := c.fullKey(dstKey)
	out, err := c.client.CopyObject(ctx, &s3.CopyObjectInput{
		Bucket:            aws.String(c.config.Bucket),
		Key:               aws.String(dstFull),
		CopySource:        aws.String(c.config.Bucket + "/" + srcFull),
		CopySourceIfMatch: aws.String(ifMatchETag),
	})
	if err != nil {
		return "", fmt.Errorf("failed to promote staging object to candidate key: %w", err)
	}
	if out != nil && out.CopyObjectResult != nil && out.CopyObjectResult.ETag != nil {
		return *out.CopyObjectResult.ETag, nil
	}
	return "", nil
}

// isNotFoundError checks if the error is a "not found" type error
func isNotFoundError(err error) bool {
	if err == nil {
		return false
	}
	errStr := err.Error()
	return strings.Contains(errStr, "NotFound") ||
		strings.Contains(errStr, "NoSuchKey") ||
		strings.Contains(errStr, "404")
}

// ListPrefix returns all object keys with the given prefix
func (c *S3Client) ListPrefix(ctx context.Context, prefix string) ([]string, error) {
	fullPrefix := c.fullKey(prefix)
	var keys []string

	paginator := s3.NewListObjectsV2Paginator(c.client, &s3.ListObjectsV2Input{
		Bucket: aws.String(c.config.Bucket),
		Prefix: aws.String(fullPrefix),
	})

	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list objects: %w", err)
		}

		for _, obj := range page.Contents {
			// Strip prefix to return relative keys
			relKey := strings.TrimPrefix(*obj.Key, c.config.Prefix)
			relKey = strings.TrimPrefix(relKey, "/")
			keys = append(keys, relKey)
		}
	}

	return keys, nil
}

// ListChildPrefixes returns the directories directly under prefix ("/"-delimited common prefixes), each relative
// to the store prefix and ending in "/". An empty path component is a directory too: "a//b" lists "a/" under "a/".
func (c *S3Client) ListChildPrefixes(ctx context.Context, prefix string) ([]string, error) {
	paginator := s3.NewListObjectsV2Paginator(c.client, &s3.ListObjectsV2Input{
		Bucket:    aws.String(c.config.Bucket),
		Prefix:    aws.String(c.fullKey(prefix)),
		Delimiter: aws.String("/"),
	})
	var children []string
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list child prefixes: %w", err)
		}
		for _, common := range page.CommonPrefixes {
			if common.Prefix == nil {
				continue
			}
			rel := strings.TrimPrefix(*common.Prefix, c.config.Prefix)
			children = append(children, strings.TrimPrefix(rel, "/"))
		}
	}
	return children, nil
}

type ListedObject struct {
	Key          string
	SizeBytes    int64
	ETag         string
	LastModified time.Time
}

// ListObjectsPage lists one page of relative object keys and their metadata.
func (c *S3Client) ListObjectsPage(ctx context.Context, prefix, cursor string) ([]ListedObject, string, error) {
	return c.listObjectsPage(ctx, prefix, cursor, 500)
}

func (c *S3Client) ListExportObjectsPage(ctx context.Context, prefix, cursor string) ([]ListedObject, string, error) {
	return c.listObjectsPage(ctx, prefix, cursor, 48)
}

func (c *S3Client) PresignExportObject(ctx context.Context, object ListedObject, expiry time.Duration) (string, error) {
	input := &s3.GetObjectInput{Bucket: aws.String(c.config.Bucket), Key: aws.String(c.fullKey(object.Key))}
	if object.ETag != "" {
		input.IfMatch = aws.String(object.ETag)
	}
	request, err := c.presignClient.PresignGetObject(ctx, input, s3.WithPresignExpires(expiry))
	if err != nil {
		return "", err
	}
	return request.URL, nil
}

func (c *S3Client) listObjectsPage(ctx context.Context, prefix, cursor string, pageSize int32) ([]ListedObject, string, error) {
	input := &s3.ListObjectsV2Input{
		Bucket:  aws.String(c.config.Bucket),
		Prefix:  aws.String(c.fullKey(prefix)),
		MaxKeys: aws.Int32(pageSize),
	}
	if cursor != "" {
		input.ContinuationToken = aws.String(cursor)
	}
	page, err := c.client.ListObjectsV2(ctx, input)
	if err != nil {
		return nil, "", fmt.Errorf("list storage objects: %w", err)
	}
	objects := make([]ListedObject, 0, len(page.Contents))
	providerPrefix := c.fullKey("")
	for _, object := range page.Contents {
		key, ok := strings.CutPrefix(aws.ToString(object.Key), providerPrefix)
		if !ok || !strings.HasPrefix(key, prefix) {
			return nil, "", fmt.Errorf("storage returned an object outside the requested prefix")
		}
		objects = append(objects, ListedObject{Key: key, SizeBytes: aws.ToInt64(object.Size), ETag: aws.ToString(object.ETag), LastModified: aws.ToTime(object.LastModified)})
	}
	if !aws.ToBool(page.IsTruncated) {
		return objects, "", nil
	}
	next := aws.ToString(page.NextContinuationToken)
	if next == "" || next == cursor {
		return nil, "", fmt.Errorf("storage returned an invalid continuation token")
	}
	return objects, next, nil
}

// GetObjectSize returns the size of an object in bytes
func (c *S3Client) GetObjectSize(ctx context.Context, key string) (int64, error) {
	fullKey := c.fullKey(key)

	resp, err := c.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
	})
	if err != nil {
		return 0, fmt.Errorf("failed to get object metadata: %w", err)
	}

	if resp.ContentLength == nil {
		return 0, nil
	}
	return *resp.ContentLength, nil
}

// BuildS3URL returns a full S3 URL for an object (for storage in database)
func (c *S3Client) BuildS3URL(key string) string {
	fullKey := c.fullKey(key)
	return fmt.Sprintf("s3://%s/%s", c.config.Bucket, fullKey)
}

// ParseS3URL extracts the raw S3 key from an s3://bucket/prefix/key URL,
// stripping the bucket name and the client's configured prefix.
func (c *S3Client) ParseS3URL(s3URL string) (string, error) {
	if !strings.HasPrefix(s3URL, "s3://") {
		return "", fmt.Errorf("not an s3:// URL: %s", s3URL)
	}
	withoutScheme := strings.TrimPrefix(s3URL, "s3://")
	_, fullKey, ok := strings.Cut(withoutScheme, "/")
	if !ok {
		return "", fmt.Errorf("no key in s3 URL: %s", s3URL)
	}
	// Strip the configured prefix so Delete()/fullKey() won't double-prepend
	if c.config.Prefix != "" {
		prefix := strings.TrimSuffix(c.config.Prefix, "/") + "/"
		fullKey = strings.TrimPrefix(fullKey, prefix)
	}
	return fullKey, nil
}

// ParseLocalS3URL is ParseS3URL with a BUCKET GUARD: it returns an error unless the URL's bucket is THIS
// client's configured bucket. ParseS3URL discards the bucket, so applying it to a foreign/remote-provider URL
// silently yields a key under the wrong backend. Callers that persist or route on the parsed key for a row
// whose backend ownership is not already proven local (e.g. the active_object_key backfill) MUST use this so a
// remote pointer can never be rewritten as a local one.
func (c *S3Client) ParseLocalS3URL(s3URL string) (string, error) {
	if !strings.HasPrefix(s3URL, "s3://") {
		return "", fmt.Errorf("not an s3:// URL: %s", s3URL)
	}
	bucket, _, ok := strings.Cut(strings.TrimPrefix(s3URL, "s3://"), "/")
	if !ok {
		return "", fmt.Errorf("no key in s3 URL: %s", s3URL)
	}
	if bucket != c.config.Bucket {
		return "", fmt.Errorf("s3 URL bucket %q is not the local bucket %q", bucket, c.config.Bucket)
	}
	return c.ParseS3URL(s3URL)
}

// DeleteByURL parses an s3://bucket/key URL and deletes the object.
func (c *S3Client) DeleteByURL(ctx context.Context, s3URL string) error {
	key, err := c.ParseS3URL(s3URL)
	if err != nil {
		return err
	}
	return c.Delete(ctx, key)
}

// BuildS3Key builds the S3 key for a clip
func (c *S3Client) BuildClipS3Key(tenantID, streamName, clipHash, format string) string {
	return fmt.Sprintf("clips/%s/%s/%s.%s", tenantID, streamName, clipHash, format)
}

// BuildDVRS3Key builds the S3 key prefix for a DVR recording
func (c *S3Client) BuildDVRS3Key(tenantID, internalName, dvrHash string) string {
	return fmt.Sprintf("dvr/%s/%s/%s", tenantID, internalName, dvrHash)
}

// Bucket returns the configured bucket name
func (c *S3Client) Bucket() string {
	return c.config.Bucket
}

// Prefix returns the configured key prefix
func (c *S3Client) Prefix() string {
	return c.config.Prefix
}

// ============================================================================
// MULTIPART UPLOAD OPERATIONS (for VOD uploads)
// ============================================================================

const (
	// MinPartSize is the minimum part size for S3 multipart uploads (5MB)
	MinPartSize = 5 * 1024 * 1024
	// DefaultPartSize is the default part size (20MB) - good balance of parallelism and requests
	DefaultPartSize = 20 * 1024 * 1024
	// MaxPartCount is the maximum number of parts S3 allows (10,000)
	MaxPartCount = 10000
)

// CompletedPart represents a completed part for multipart upload
type CompletedPart struct {
	PartNumber int
	ETag       string
}

// UploadPart represents a part with its presigned URL
type UploadPart struct {
	PartNumber   int
	PresignedURL string
}

// UploadedPart represents a part that S3 has already received, as returned by ListParts.
// Distinct from CompletedPart (sent at finalize time) and UploadPart (presigned URL handed out).
type UploadedPart struct {
	PartNumber int
	ETag       string
	SizeBytes  int64
}

// CalculatePartSize determines optimal part size and count for a given file size.
// Returns partSize (bytes) and partCount.
func CalculatePartSize(totalSize int64) (partSize int64, partCount int) {
	// Start with default part size
	partSize = DefaultPartSize

	// Calculate number of parts with default size
	partCount = int((totalSize + partSize - 1) / partSize)

	// If too many parts, increase part size
	if partCount > MaxPartCount {
		// Calculate minimum part size to stay under limit
		partSize = (totalSize + MaxPartCount - 1) / MaxPartCount
		// Round up to next MB for cleaner numbers
		partSize = ((partSize + 1024*1024 - 1) / (1024 * 1024)) * 1024 * 1024
		partCount = int((totalSize + partSize - 1) / partSize)
	}

	// Ensure minimum part size (except for last part)
	if partSize < MinPartSize && partCount > 1 {
		partSize = MinPartSize
		partCount = int((totalSize + partSize - 1) / partSize)
	}

	return partSize, partCount
}

// CreateMultipartUpload initiates a multipart upload and returns the upload ID.
// This should be called at the start of a VOD upload process.
func (c *S3Client) CreateMultipartUpload(ctx context.Context, key string, contentType string) (string, error) {
	fullKey := c.fullKey(key)

	input := &s3.CreateMultipartUploadInput{
		Bucket: aws.String(c.config.Bucket),
		Key:    aws.String(fullKey),
	}
	if contentType != "" {
		input.ContentType = aws.String(contentType)
	}

	resp, err := c.client.CreateMultipartUpload(ctx, input)
	if err != nil {
		return "", fmt.Errorf("failed to create multipart upload: %w", err)
	}

	c.logger.WithFields(logging.Fields{
		"bucket":      c.config.Bucket,
		"key":         fullKey,
		"upload_id":   *resp.UploadId,
		"contentType": contentType,
	}).Info("Created multipart upload")

	return *resp.UploadId, nil
}

// GeneratePresignedUploadPart generates a presigned URL for uploading a single part.
// Part numbers are 1-indexed (S3 requirement).
func (c *S3Client) GeneratePresignedUploadPart(key, uploadID string, partNumber int, expiry time.Duration) (string, error) {
	if expiry == 0 {
		expiry = 2 * time.Hour // Longer expiry for multipart uploads
	}

	fullKey := c.fullKey(key)

	req, err := c.presignClient.PresignUploadPart(context.Background(), &s3.UploadPartInput{
		Bucket:     aws.String(c.config.Bucket),
		Key:        aws.String(fullKey),
		UploadId:   aws.String(uploadID),
		PartNumber: aws.Int32(int32(partNumber)),
	}, s3.WithPresignExpires(expiry))
	if err != nil {
		return "", fmt.Errorf("failed to generate presigned upload part URL: %w", err)
	}

	return req.URL, nil
}

// GeneratePresignedUploadParts generates presigned URLs for all parts of a multipart upload.
// Returns a slice of UploadPart structs with part numbers and presigned URLs.
func (c *S3Client) GeneratePresignedUploadParts(key, uploadID string, partCount int, expiry time.Duration) ([]UploadPart, error) {
	parts := make([]UploadPart, partCount)

	for i := 1; i <= partCount; i++ {
		url, err := c.GeneratePresignedUploadPart(key, uploadID, i, expiry)
		if err != nil {
			return nil, fmt.Errorf("failed to generate presigned URL for part %d: %w", i, err)
		}
		parts[i-1] = UploadPart{
			PartNumber:   i,
			PresignedURL: url,
		}
	}

	c.logger.WithFields(logging.Fields{
		"bucket":     c.config.Bucket,
		"key":        key,
		"upload_id":  uploadID,
		"part_count": partCount,
		"expiry":     expiry,
	}).Info("Generated presigned URLs for multipart upload")

	return parts, nil
}

// CompleteMultipartUpload finalizes a multipart upload after all parts are uploaded.
// Parts must include PartNumber and ETag for each uploaded part.
func (c *S3Client) CompleteMultipartUpload(ctx context.Context, key, uploadID string, parts []CompletedPart) error {
	fullKey := c.fullKey(key)

	// Convert to S3 types
	completedParts := make([]types.CompletedPart, len(parts))
	for i, p := range parts {
		completedParts[i] = types.CompletedPart{
			PartNumber: aws.Int32(int32(p.PartNumber)),
			ETag:       aws.String(p.ETag),
		}
	}

	_, err := c.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket:   aws.String(c.config.Bucket),
		Key:      aws.String(fullKey),
		UploadId: aws.String(uploadID),
		MultipartUpload: &types.CompletedMultipartUpload{
			Parts: completedParts,
		},
	})
	if err != nil {
		return fmt.Errorf("failed to complete multipart upload: %w", err)
	}

	c.logger.WithFields(logging.Fields{
		"bucket":    c.config.Bucket,
		"key":       fullKey,
		"upload_id": uploadID,
		"parts":     len(parts),
	}).Info("Completed multipart upload")

	return nil
}

// ListUploadedParts returns the parts S3 has already received for an in-flight multipart upload.
// Used to reconcile client-side resume state with server truth.
func (c *S3Client) ListUploadedParts(ctx context.Context, key, uploadID string) ([]UploadedPart, error) {
	fullKey := c.fullKey(key)

	paginator := s3.NewListPartsPaginator(c.client, &s3.ListPartsInput{
		Bucket:   aws.String(c.config.Bucket),
		Key:      aws.String(fullKey),
		UploadId: aws.String(uploadID),
	})

	var out []UploadedPart
	for paginator.HasMorePages() {
		resp, err := paginator.NextPage(ctx)
		if err != nil {
			return nil, fmt.Errorf("failed to list uploaded parts: %w", err)
		}
		out = append(out, mapListedParts(resp.Parts)...)
	}
	return out, nil
}

// LongestUploadURL is the longest time a presigned PUT stays valid. An object
// can still arrive that long after its upload was refused.
const LongestUploadURL = 30 * time.Minute

// OpenUpload is a multipart upload that was neither completed nor aborted. Its
// parts take storage and no object listing shows them.
type OpenUpload struct {
	Key      string
	UploadID string
}

// ListMultipartUploads returns the open multipart uploads of the keys under prefix.
func (c *S3Client) ListMultipartUploads(ctx context.Context, prefix string) ([]OpenUpload, error) {
	input := &s3.ListMultipartUploadsInput{Bucket: aws.String(c.config.Bucket), Prefix: aws.String(c.fullKey(prefix))}
	providerPrefix := c.fullKey("")
	var open []OpenUpload
	for {
		page, err := c.client.ListMultipartUploads(ctx, input)
		if err != nil {
			return nil, fmt.Errorf("failed to list multipart uploads: %w", err)
		}
		for _, upload := range page.Uploads {
			key, ok := strings.CutPrefix(aws.ToString(upload.Key), providerPrefix)
			if !ok || !strings.HasPrefix(key, prefix) {
				return nil, fmt.Errorf("storage returned an upload outside the requested prefix")
			}
			open = append(open, OpenUpload{Key: key, UploadID: aws.ToString(upload.UploadId)})
		}
		if !aws.ToBool(page.IsTruncated) {
			return open, nil
		}
		if page.NextKeyMarker == nil || aws.ToString(page.NextKeyMarker) == aws.ToString(input.KeyMarker) &&
			aws.ToString(page.NextUploadIdMarker) == aws.ToString(input.UploadIdMarker) {
			return nil, fmt.Errorf("storage returned a truncated upload listing without a next page")
		}
		input.KeyMarker, input.UploadIdMarker = page.NextKeyMarker, page.NextUploadIdMarker
	}
}

// mapListedParts converts SDK part records into our UploadedPart shape.
// Skips entries with no part number; strips quoted ETags.
func mapListedParts(parts []types.Part) []UploadedPart {
	out := make([]UploadedPart, 0, len(parts))
	for _, p := range parts {
		if p.PartNumber == nil {
			continue
		}
		etag := ""
		if p.ETag != nil {
			etag = strings.Trim(*p.ETag, "\"")
		}
		size := int64(0)
		if p.Size != nil {
			size = *p.Size
		}
		out = append(out, UploadedPart{
			PartNumber: int(*p.PartNumber),
			ETag:       etag,
			SizeBytes:  size,
		})
	}
	return out
}

// MissingPartNumbers returns the 1..total set minus parts already in `uploaded`.
func MissingPartNumbers(uploaded []UploadedPart, total int) []int {
	have := make(map[int]struct{}, len(uploaded))
	for _, p := range uploaded {
		have[p.PartNumber] = struct{}{}
	}
	missing := make([]int, 0, total)
	for i := 1; i <= total; i++ {
		if _, ok := have[i]; !ok {
			missing = append(missing, i)
		}
	}
	return missing
}

// AbortMultipartUpload cancels an in-progress multipart upload.
// This should be called if the upload fails or is cancelled.
func (c *S3Client) AbortMultipartUpload(ctx context.Context, key, uploadID string) error {
	fullKey := c.fullKey(key)

	_, err := c.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket:   aws.String(c.config.Bucket),
		Key:      aws.String(fullKey),
		UploadId: aws.String(uploadID),
	})
	if err != nil {
		return fmt.Errorf("failed to abort multipart upload: %w", err)
	}

	c.logger.WithFields(logging.Fields{
		"bucket":    c.config.Bucket,
		"key":       fullKey,
		"upload_id": uploadID,
	}).Info("Aborted multipart upload")

	return nil
}

// BuildVodS3Key builds the S3 key for a VOD upload
func (c *S3Client) BuildVodS3Key(tenantID, artifactHash, filename string) string {
	// Extract extension from filename
	ext := "mp4" // default
	if idx := strings.LastIndex(filename, "."); idx >= 0 && idx < len(filename)-1 {
		ext = filename[idx+1:]
	}
	return fmt.Sprintf("vod/%s/%s/%s.%s", tenantID, artifactHash, artifactHash, ext)
}

// GeneratePresignedGETAttachment keeps browser downloads separate from playback delivery.
func (c *S3Client) GeneratePresignedGETAttachment(ctx context.Context, key, filename string, expiry time.Duration) (string, error) {
	disposition := mime.FormatMediaType("attachment", map[string]string{"filename": filename})
	req, err := c.presignClient.PresignGetObject(ctx, &s3.GetObjectInput{
		Bucket: aws.String(c.config.Bucket), Key: aws.String(c.fullKey(key)),
		ResponseContentDisposition: aws.String(disposition),
	}, s3.WithPresignExpires(expiry))
	if err != nil {
		return "", fmt.Errorf("presign original download: %w", err)
	}
	return req.URL, nil
}

// ErrVersionsNotListed says that the store does not show whether it keeps old
// versions of deleted and overwritten objects.
var ErrVersionsNotListed = errors.New("the store does not list object versions")

// DeleteVersions deletes every version and delete marker of the keys under
// prefix and returns how many. ErrVersionsNotListed means that old versions may
// remain; every other error is worth another try.
func (c *S3Client) DeleteVersions(ctx context.Context, prefix string) (int, error) {
	fullPrefix := c.fullKey(prefix)
	input := &s3.ListObjectVersionsInput{Bucket: aws.String(c.config.Bucket), Prefix: aws.String(fullPrefix)}
	deleted := 0
	for {
		page, err := c.listVersions(ctx, input)
		if err != nil {
			return deleted, err
		}
		var objects []types.ObjectIdentifier
		for _, version := range page.Versions {
			objects = append(objects, types.ObjectIdentifier{Key: version.Key, VersionId: version.VersionId})
		}
		for _, marker := range page.DeleteMarkers {
			objects = append(objects, types.ObjectIdentifier{Key: marker.Key, VersionId: marker.VersionId})
		}
		for _, object := range objects {
			if !strings.HasPrefix(aws.ToString(object.Key), fullPrefix) {
				return deleted, fmt.Errorf("storage returned a version outside the requested prefix")
			}
		}
		if len(objects) > 0 {
			out, deleteErr := c.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{Bucket: aws.String(c.config.Bucket), Delete: &types.Delete{Objects: objects}})
			if deleteErr != nil {
				return deleted, fmt.Errorf("failed to delete object versions: %w", deleteErr)
			}
			deleted += len(objects) - len(out.Errors)
			if len(out.Errors) > 0 {
				kept := out.Errors[0]
				return deleted, fmt.Errorf("failed to delete %d of %d object versions, first %s: %s: %s", len(out.Errors), len(objects),
					aws.ToString(kept.Key), aws.ToString(kept.Code), aws.ToString(kept.Message))
			}
		}
		if !aws.ToBool(page.IsTruncated) {
			break
		}
		if page.NextKeyMarker == nil || aws.ToString(page.NextKeyMarker) == aws.ToString(input.KeyMarker) &&
			aws.ToString(page.NextVersionIdMarker) == aws.ToString(input.VersionIdMarker) {
			return deleted, fmt.Errorf("storage returned a truncated version listing without a next page")
		}
		input.KeyMarker, input.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
	if deleted > 0 {
		return deleted, nil
	}
	return 0, c.confirmVersionListing(ctx)
}

// VisitVersions calls visit with the key of every version and delete marker
// under prefix, without the client's own prefix.
func (c *S3Client) VisitVersions(ctx context.Context, prefix string, visit func(key string)) error {
	fullPrefix, own := c.fullKey(prefix), c.fullKey("")
	input := &s3.ListObjectVersionsInput{Bucket: aws.String(c.config.Bucket), Prefix: aws.String(fullPrefix)}
	for {
		page, err := c.listVersions(ctx, input)
		if err != nil {
			return err
		}
		for _, version := range page.Versions {
			visit(strings.TrimPrefix(aws.ToString(version.Key), own))
		}
		for _, marker := range page.DeleteMarkers {
			visit(strings.TrimPrefix(aws.ToString(marker.Key), own))
		}
		if !aws.ToBool(page.IsTruncated) {
			return nil
		}
		if page.NextKeyMarker == nil || aws.ToString(page.NextKeyMarker) == aws.ToString(input.KeyMarker) &&
			aws.ToString(page.NextVersionIdMarker) == aws.ToString(input.VersionIdMarker) {
			return fmt.Errorf("storage returned a truncated version listing without a next page")
		}
		input.KeyMarker, input.VersionIdMarker = page.NextKeyMarker, page.NextVersionIdMarker
	}
}

// KeepsVersions reports whether the bucket keeps old versions, or did before
// versioning was suspended. ErrVersionsNotListed means that the store does not
// tell.
func (c *S3Client) KeepsVersions(ctx context.Context) (bool, error) {
	out, err := c.client.GetBucketVersioning(ctx, &s3.GetBucketVersioningInput{Bucket: aws.String(c.config.Bucket)})
	if err != nil {
		return false, versionRefusal(err)
	}
	return out.Status != "", nil
}

// versionRefusal tells a store that does not answer about versions from a
// failure that is worth another try.
func versionRefusal(err error) error {
	var refusal smithy.APIError
	if errors.As(err, &refusal) {
		switch refusal.ErrorCode() {
		case "NotImplemented", "MethodNotAllowed", "AccessDenied":
			return fmt.Errorf("%w: %s", ErrVersionsNotListed, refusal.ErrorCode())
		}
	}
	return fmt.Errorf("failed to read object versions: %w", err)
}

func (c *S3Client) listVersions(ctx context.Context, input *s3.ListObjectVersionsInput) (*s3.ListObjectVersionsOutput, error) {
	page, err := c.client.ListObjectVersions(ctx, input)
	if err != nil {
		return nil, versionRefusal(err)
	}
	return page, nil
}

// confirmVersionListing tells an empty version listing from a store that
// ignores the request. Every existing object has at least one version, also in
// a bucket without versioning.
func (c *S3Client) confirmVersionListing(ctx context.Context) error {
	objects, err := c.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(c.config.Bucket), Prefix: aws.String(c.fullKey("")), MaxKeys: aws.Int32(1),
	})
	if err != nil {
		return fmt.Errorf("failed to list objects: %w", err)
	}
	if len(objects.Contents) == 0 {
		return nil
	}
	key := objects.Contents[0].Key
	page, err := c.listVersions(ctx, &s3.ListObjectVersionsInput{Bucket: aws.String(c.config.Bucket), Prefix: key, MaxKeys: aws.Int32(1)})
	if err != nil {
		return err
	}
	if len(page.Versions)+len(page.DeleteMarkers) > 0 {
		return nil
	}
	if _, err = c.client.HeadObject(ctx, &s3.HeadObjectInput{Bucket: aws.String(c.config.Bucket), Key: key}); err != nil {
		return fmt.Errorf("failed to compare the version listing with an object: %w", err)
	}
	return fmt.Errorf("%w: it answers without the versions of existing objects", ErrVersionsNotListed)
}
