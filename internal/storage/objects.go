package storage

import (
	"context"
	"errors"
	"fmt"
	"math"
	"net/url"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/smithy-go"

	"github.com/AmbientWare/lazycloud/internal/apitypes"
	"github.com/AmbientWare/lazycloud/internal/pick"
)

const (
	// maxParts is S3's part limit for one multipart upload.
	maxParts = 10_000
	// maxCopyBytes is the largest object one CopyObject can copy; larger
	// objects copy in parts of copyPartBytes.
	maxCopyBytes  = 5 << 30
	copyPartBytes = 1 << 30
	// maxPresignLifetime is the longest a SigV4 presigned URL can last.
	maxPresignLifetime = 7 * 24 * time.Hour
	// deleteBatch is the most keys one DeleteObjects call removes.
	deleteBatch = 1000
)

func isNotFound(err error) bool {
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && (apiErr.ErrorCode() == "NotFound" || apiErr.ErrorCode() == "NoSuchKey")
}

func partNumber(n int) (int32, error) {
	if n < 1 || n > maxParts {
		return 0, apitypes.Invalid("part number %d is not between 1 and %d", n, maxParts)
	}
	return int32(n), nil
}

func pageLimit(limit int) (int32, error) {
	if limit < 1 || limit > math.MaxInt32 {
		return 0, apitypes.Invalid("limit %d is not a positive page size", limit)
	}
	return int32(limit), nil
}

// presignPart returns a presigned PUT of one multipart part. A part signed
// with a size fails its signature at any other Content-Length.
func (s *Storage) presignPart(ctx context.Context, b bucketClient, key, uploadID string, number int, size *int64, lifetime time.Duration) (string, error) {
	part, err := partNumber(number)
	if err != nil {
		return "", err
	}
	req, err := b.presign.PresignUploadPart(ctx, &s3.UploadPartInput{
		Bucket: aws.String(b.name), Key: aws.String(key), UploadId: aws.String(uploadID), PartNumber: aws.Int32(part), ContentLength: size,
	}, s3.WithPresignExpires(lifetime))
	if err != nil {
		return "", fmt.Errorf("presign part %d: %w", number, err)
	}
	return req.URL, nil
}

func (s *Storage) startMultipart(ctx context.Context, b bucketClient, key, contentType string, size, partSize int64, lifetime time.Duration) (string, []apitypes.UploadPart, error) {
	count := max(pick.CeilDiv(size, partSize), 1)
	if count > maxParts {
		return "", nil, apitypes.Invalid("%d bytes in parts of %d bytes needs more than %d parts", size, partSize, maxParts)
	}
	input := &s3.CreateMultipartUploadInput{Bucket: aws.String(b.name), Key: aws.String(key)}
	if contentType != "" {
		input.ContentType = aws.String(contentType)
	}
	created, err := b.client.CreateMultipartUpload(ctx, input)
	if err != nil {
		return "", nil, fmt.Errorf("create multipart upload: %w", err)
	}
	uploadID := aws.ToString(created.UploadId)
	parts := make([]apitypes.UploadPart, 0, count)
	for n := range count {
		offset := n * partSize
		url, err := s.presignPart(ctx, b, key, uploadID, int(n+1), nil, lifetime)
		if err != nil {
			return "", nil, err
		}
		parts = append(parts, apitypes.UploadPart{
			Number: int(n + 1), Offset: offset, SizeBytes: min(partSize, size-offset), Url: url,
		})
	}
	return uploadID, parts, nil
}

func (s *Storage) completeMultipart(ctx context.Context, b bucketClient, key, uploadID string, parts []apitypes.CompletedPart) error {
	completed := make([]s3types.CompletedPart, len(parts))
	for n, p := range parts {
		number, err := partNumber(p.Number)
		if err != nil {
			return err
		}
		completed[n] = s3types.CompletedPart{PartNumber: aws.Int32(number), ETag: aws.String(p.Etag)}
	}
	_, err := b.client.CompleteMultipartUpload(ctx, &s3.CompleteMultipartUploadInput{
		Bucket: aws.String(b.name), Key: aws.String(key), UploadId: aws.String(uploadID),
		MultipartUpload: &s3types.CompletedMultipartUpload{Parts: completed},
	})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) {
		switch apiErr.ErrorCode() {
		case "NoSuchUpload":
			return ErrNotFound
		case "InvalidPart", "InvalidPartOrder", "EntityTooSmall", "MalformedXML":
			return apitypes.Invalid("the upload cannot complete: %s", apiErr.ErrorMessage())
		}
	}
	if err != nil {
		return fmt.Errorf("complete multipart upload: %w", err)
	}
	return nil
}

func (s *Storage) abortMultipart(ctx context.Context, b bucketClient, key, uploadID string) error {
	_, err := b.client.AbortMultipartUpload(ctx, &s3.AbortMultipartUploadInput{
		Bucket: aws.String(b.name), Key: aws.String(key), UploadId: aws.String(uploadID),
	})
	var apiErr smithy.APIError
	if errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchUpload" {
		return nil
	}
	if err != nil {
		return fmt.Errorf("abort multipart upload: %w", err)
	}
	return nil
}

type objectInfo struct {
	Key      string
	Size     int64
	Modified time.Time
	ETag     string
	SHA256   string
}

// head returns the object at key in b, or ErrNotFound. HEAD has no body,
// so a missing bucket is ErrNotFound too.
func head(ctx context.Context, b bucketClient, key string) (objectInfo, error) {
	out, err := b.client.HeadObject(ctx, &s3.HeadObjectInput{
		Bucket: aws.String(b.name), Key: aws.String(key), ChecksumMode: s3types.ChecksumModeEnabled,
	})
	if isNotFound(err) {
		return objectInfo{}, ErrNotFound
	}
	if err != nil {
		return objectInfo{}, fmt.Errorf("head %s: %w", key, err)
	}
	return objectInfo{
		Key: key, Size: aws.ToInt64(out.ContentLength), Modified: aws.ToTime(out.LastModified),
		ETag: aws.ToString(out.ETag), SHA256: aws.ToString(out.ChecksumSHA256),
	}, nil
}

func (s *Storage) eachObject(ctx context.Context, b bucketClient, prefix string, fn func([]objectInfo) error) error {
	pages := s3.NewListObjectsV2Paginator(b.client, &s3.ListObjectsV2Input{Bucket: aws.String(b.name), Prefix: aws.String(prefix)})
	for pages.HasMorePages() {
		page, err := pages.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("list objects: %w", err)
		}
		batch := make([]objectInfo, len(page.Contents))
		for n, o := range page.Contents {
			batch[n] = objectInfo{Key: aws.ToString(o.Key), Size: aws.ToInt64(o.Size), Modified: aws.ToTime(o.LastModified)}
		}
		if err := fn(batch); err != nil {
			return err
		}
	}
	return nil
}

func (s *Storage) deleteKeys(ctx context.Context, b bucketClient, keys []string) error {
	failed, err := s.tryDeleteKeys(ctx, b, keys)
	if err != nil {
		return err
	}
	for key, reason := range failed {
		return fmt.Errorf("delete %s: %s", key, reason)
	}
	return nil
}

func (s *Storage) tryDeleteKeys(ctx context.Context, b bucketClient, keys []string) (map[string]string, error) {
	failed := map[string]string{}
	for start := 0; start < len(keys); start += deleteBatch {
		batch := keys[start:min(start+deleteBatch, len(keys))]
		objects := make([]s3types.ObjectIdentifier, len(batch))
		for n, key := range batch {
			objects[n] = s3types.ObjectIdentifier{Key: aws.String(key)}
		}
		out, err := b.client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
			Bucket: aws.String(b.name), Delete: &s3types.Delete{Objects: objects, Quiet: aws.Bool(true)},
		})
		if err != nil {
			return nil, fmt.Errorf("delete objects: %w", err)
		}
		// Garage reports a key already gone, which S3 counts as deleted.
		for _, e := range out.Errors {
			if aws.ToString(e.Code) != "NoSuchKey" {
				failed[aws.ToString(e.Key)] = aws.ToString(e.Message)
			}
		}
	}
	return failed, nil
}

// DefaultDeleteChunk is production's Config.DeleteChunk.
const DefaultDeleteChunk = 1000

func (s *Storage) deletePrefixChunk(ctx context.Context, b bucketClient, prefix string) (bool, error) {
	uploads, err := b.client.ListMultipartUploads(ctx, &s3.ListMultipartUploadsInput{
		Bucket: aws.String(b.name), Prefix: aws.String(prefix), MaxUploads: aws.Int32(s.config.DeleteChunk),
	})
	if err != nil {
		return false, fmt.Errorf("list multipart uploads: %w", err)
	}
	for _, u := range uploads.Uploads {
		if err := s.abortMultipart(ctx, b, aws.ToString(u.Key), aws.ToString(u.UploadId)); err != nil {
			return false, err
		}
	}
	out, err := b.client.ListObjectsV2(ctx, &s3.ListObjectsV2Input{
		Bucket: aws.String(b.name), Prefix: aws.String(prefix), MaxKeys: aws.Int32(s.config.DeleteChunk),
	})
	if err != nil {
		return false, fmt.Errorf("list objects: %w", err)
	}
	keys := make([]string, len(out.Contents))
	for n, o := range out.Contents {
		keys[n] = aws.ToString(o.Key)
	}
	if err := s.deleteKeys(ctx, b, keys); err != nil {
		return false, err
	}
	return !aws.ToBool(out.IsTruncated) && !aws.ToBool(uploads.IsTruncated), nil
}

func (s *Storage) copyObject(ctx context.Context, b bucketClient, from objectInfo, to string) error {
	// CopySource is a URL path: each key segment is escaped, or a key
	// holding "%20" would copy another object.
	segments := strings.Split(from.Key, "/")
	for n, segment := range segments {
		segments[n] = url.PathEscape(segment)
	}
	source := b.name + "/" + strings.Join(segments, "/")
	if from.Size <= maxCopyBytes {
		if _, err := b.client.CopyObject(ctx, &s3.CopyObjectInput{
			Bucket: aws.String(b.name), Key: aws.String(to), CopySource: aws.String(source),
		}); err != nil {
			return fmt.Errorf("copy %s: %w", from.Key, err)
		}
		return nil
	}
	created, err := b.client.CreateMultipartUpload(ctx, &s3.CreateMultipartUploadInput{Bucket: aws.String(b.name), Key: aws.String(to)})
	if err != nil {
		return fmt.Errorf("start copy of %s: %w", from.Key, err)
	}
	uploadID := aws.ToString(created.UploadId)
	var parts []apitypes.CompletedPart
	for offset, n := int64(0), 1; offset < from.Size; offset, n = offset+copyPartBytes, n+1 {
		end := min(offset+copyPartBytes, from.Size) - 1
		number, err := partNumber(n)
		if err != nil {
			return errors.Join(err, s.abortMultipart(context.WithoutCancel(ctx), b, to, uploadID))
		}
		out, err := b.client.UploadPartCopy(ctx, &s3.UploadPartCopyInput{
			Bucket: aws.String(b.name), Key: aws.String(to), UploadId: aws.String(uploadID),
			PartNumber: aws.Int32(number), CopySource: aws.String(source),
			CopySourceRange: aws.String(fmt.Sprintf("bytes=%d-%d", offset, end)),
		})
		if err != nil {
			return errors.Join(fmt.Errorf("copy part %d of %s: %w", n, from.Key, err), s.abortMultipart(context.WithoutCancel(ctx), b, to, uploadID))
		}
		parts = append(parts, apitypes.CompletedPart{Number: n, Etag: aws.ToString(out.CopyPartResult.ETag)})
	}
	return s.completeMultipart(ctx, b, to, uploadID, parts)
}

func presignLifetime(seconds *int) time.Duration {
	lifetime := time.Hour
	if seconds != nil {
		lifetime = time.Duration(*seconds) * time.Second
	}
	return min(max(lifetime, time.Second), maxPresignLifetime)
}
