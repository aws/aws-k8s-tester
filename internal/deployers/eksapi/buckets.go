package eksapi

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/aws/arn"
	"github.com/aws/aws-sdk-go-v2/service/s3"
	s3types "github.com/aws/aws-sdk-go-v2/service/s3/types"
	"github.com/aws/aws-sdk-go-v2/service/s3files"
	s3filestypes "github.com/aws/aws-sdk-go-v2/service/s3files/types"
	"github.com/aws/smithy-go"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	// maxDeleteObjects is the most objects a single S3 DeleteObjects call accepts
	maxDeleteObjects = 1000
	// orphanedBucketPrefix is the name prefix of the S3 Files test buckets the janitor may delete
	// once their stack is gone, so other buckets named after a kubetest2 stack are never touched
	orphanedBucketPrefix = "nitro-sandbox-e2e-s3f-"
)

// s3FilesBucketAPI is the part of the S3 Files client used to delete a file system and find its bucket
type s3FilesBucketAPI interface {
	s3files.ListFileSystemsAPIClient
	GetFileSystem(ctx context.Context, params *s3files.GetFileSystemInput, optFns ...func(*s3files.Options)) (*s3files.GetFileSystemOutput, error)
	DeleteFileSystem(ctx context.Context, params *s3files.DeleteFileSystemInput, optFns ...func(*s3files.Options)) (*s3files.DeleteFileSystemOutput, error)
}

// s3BucketAPI is the part of the S3 client used to empty and delete a bucket
type s3BucketAPI interface {
	s3.ListObjectVersionsAPIClient
	DeleteObjects(ctx context.Context, params *s3.DeleteObjectsInput, optFns ...func(*s3.Options)) (*s3.DeleteObjectsOutput, error)
	DeleteBucket(ctx context.Context, params *s3.DeleteBucketInput, optFns ...func(*s3.Options)) (*s3.DeleteBucketOutput, error)
}

// deleteS3FilesFileSystemAndBucket deletes an S3 Files file system, waits for the delete to finish
// (it runs in the background, and S3 refuses to delete a bucket that still has a file system attached),
// then deletes its bucket. If the file system is still deleting after timeout, its bucket is left
// for the orphaned bucket sweep, so the stack deletion isn't blocked.
func deleteS3FilesFileSystemAndBucket(ctx context.Context, s3FilesClient s3FilesBucketAPI, s3Client s3BucketAPI, fileSystemID string, pollInterval, timeout time.Duration) error {
	var notFound *s3filestypes.ResourceNotFoundException
	fs, err := s3FilesClient.GetFileSystem(ctx, &s3files.GetFileSystemInput{
		FileSystemId: aws.String(fileSystemID),
	})
	if errors.As(err, &notFound) {
		return nil
	} else if err != nil {
		return err
	}
	// ForceDelete drops data not yet exported to the bucket. Without it, the
	// delete fails after the mount targets are gone, and the file system can
	// no longer be found from the VPC on the next pass.
	if _, err := s3FilesClient.DeleteFileSystem(ctx, &s3files.DeleteFileSystemInput{
		FileSystemId: aws.String(fileSystemID),
		ForceDelete:  aws.Bool(true),
	}); err != nil && !errors.As(err, &notFound) {
		return err
	}
	err = wait.PollUntilContextTimeout(ctx, pollInterval, timeout, true, func(ctx context.Context) (bool, error) {
		_, err := s3FilesClient.GetFileSystem(ctx, &s3files.GetFileSystemInput{
			FileSystemId: aws.String(fileSystemID),
		})
		if errors.As(err, &notFound) {
			return true, nil
		}
		return false, err
	})
	if wait.Interrupted(err) {
		slog.Warn("S3 Files file system is still deleting, leaving its bucket for a later run", "fileSystem", fileSystemID, "bucket", aws.ToString(fs.Bucket))
		return nil
	} else if err != nil {
		return fmt.Errorf("failed to wait for S3 Files file system %s to be deleted: %w", fileSystemID, err)
	}
	return deleteS3FilesBucket(ctx, s3Client, s3FilesClient, aws.ToString(fs.Bucket), fileSystemID)
}

// deleteS3FilesBucket deletes a bucket left behind by an S3 Files file system,
// along with every object version and delete marker in it.
// The bucket is kept if any S3 Files file system other than deletedFileSystemID still uses it.
// deletedFileSystemID is the file system that was just deleted, which may still be listed while it is deleting;
// it is empty when no file system is known to have used the bucket.
func deleteS3FilesBucket(ctx context.Context, s3Client s3BucketAPI, s3FilesClient s3files.ListFileSystemsAPIClient, bucketARN, deletedFileSystemID string) error {
	bucket, err := bucketNameFromARN(bucketARN)
	if err != nil {
		return err
	}
	var fileSystems []s3filestypes.ListFileSystemsDescription
	paginator := s3files.NewListFileSystemsPaginator(s3FilesClient, &s3files.ListFileSystemsInput{
		Bucket: aws.String(bucketARN),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("failed to list S3 Files file systems using bucket %s: %w", bucket, err)
		}
		fileSystems = append(fileSystems, page.FileSystems...)
	}
	if others := otherFileSystemsUsingBucket(fileSystems, deletedFileSystemID); len(others) > 0 {
		slog.Info("not deleting bucket used by other S3 Files file systems", "bucket", bucket, "fileSystems", others)
		return nil
	}
	slog.Info("deleting leaked bucket", "bucket", bucket, "fileSystem", deletedFileSystemID)
	objects := 0
	versions := s3.NewListObjectVersionsPaginator(s3Client, &s3.ListObjectVersionsInput{
		Bucket: aws.String(bucket),
	})
	for versions.HasMorePages() {
		page, err := versions.NextPage(ctx)
		if err != nil {
			if isNoSuchBucket(err) {
				return nil
			}
			return fmt.Errorf("failed to list object versions in bucket %s: %w", bucket, err)
		}
		for _, batch := range objectVersionBatches(page.Versions, page.DeleteMarkers) {
			out, err := s3Client.DeleteObjects(ctx, &s3.DeleteObjectsInput{
				Bucket: aws.String(bucket),
				Delete: &s3types.Delete{Objects: batch, Quiet: aws.Bool(true)},
			})
			if err != nil {
				return fmt.Errorf("failed to delete object versions in bucket %s: %w", bucket, err)
			}
			if len(out.Errors) > 0 {
				first := out.Errors[0]
				return fmt.Errorf("failed to delete %d object versions in bucket %s, first: %s (version %s): %s",
					len(out.Errors), bucket, aws.ToString(first.Key), aws.ToString(first.VersionId), aws.ToString(first.Message))
			}
			objects += len(batch)
		}
	}
	if _, err := s3Client.DeleteBucket(ctx, &s3.DeleteBucketInput{
		Bucket: aws.String(bucket),
	}); err != nil && !isNoSuchBucket(err) {
		var apiErr smithy.APIError
		if errors.As(err, &apiErr) && apiErr.ErrorCode() == "BucketHasS3FileSystemAttached" {
			slog.Warn("bucket still has an S3 Files file system attached, leaving it for a later run", "bucket", bucket, "fileSystem", deletedFileSystemID)
			return nil
		}
		return fmt.Errorf("failed to delete bucket %s: %w", bucket, err)
	}
	slog.Info("deleted leaked bucket", "bucket", bucket, "fileSystem", deletedFileSystemID, "objectVersions", objects)
	return nil
}

// deleteOrphanedS3FilesBuckets deletes buckets named after a kubetest2 stack that no longer exists,
// once they are older than maxAge and no S3 Files file system uses them.
// The stack sweep can't reach these: they belonged to S3 Files file systems of stacks that were already deleted.
func deleteOrphanedS3FilesBuckets(ctx context.Context, s3Client *s3.Client, s3FilesClient *s3files.Client, region string, liveStackNames []string, maxAge time.Duration) error {
	var buckets []s3types.Bucket
	paginator := s3.NewListBucketsPaginator(s3Client, &s3.ListBucketsInput{
		BucketRegion: aws.String(region),
	})
	for paginator.HasMorePages() {
		page, err := paginator.NextPage(ctx)
		if err != nil {
			return fmt.Errorf("failed to list buckets: %w", err)
		}
		buckets = append(buckets, page.Buckets...)
	}
	var errs []error
	for _, bucketARN := range orphanedBucketARNs(buckets, liveStackNames, time.Now(), maxAge) {
		if err := deleteS3FilesBucket(ctx, s3Client, s3FilesClient, bucketARN, ""); err != nil {
			slog.Error("failed to delete orphaned bucket", "bucket", bucketARN, "error", err)
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// orphanedBucketARNs returns the buckets whose name starts with orphanedBucketPrefix and contains
// a kubetest2 resource ID that matches no live stack, and that are older than maxAge. Bucket names are limited to 63 characters, so the ID in the name may be truncated;
// it matches a stack whose name starts with it.
func orphanedBucketARNs(buckets []s3types.Bucket, liveStackNames []string, now time.Time, maxAge time.Duration) []string {
	var arns []string
	for _, bucket := range buckets {
		name := aws.ToString(bucket.Name)
		if !strings.HasPrefix(name, orphanedBucketPrefix) {
			continue
		}
		i := strings.Index(name, ResourcePrefix)
		if i < 0 {
			continue
		}
		resourceID := name[i:]
		if slices.ContainsFunc(liveStackNames, func(stack string) bool { return strings.HasPrefix(stack, resourceID) }) {
			continue
		}
		if bucket.CreationDate == nil || now.Sub(*bucket.CreationDate) < maxAge {
			continue
		}
		arns = append(arns, aws.ToString(bucket.BucketArn))
	}
	return arns
}

// bucketNameFromARN returns the bucket name from an S3 bucket ARN, e.g. arn:aws:s3:::my-bucket
func bucketNameFromARN(bucketARN string) (string, error) {
	parsed, err := arn.Parse(bucketARN)
	if err != nil {
		return "", fmt.Errorf("invalid bucket ARN %q: %w", bucketARN, err)
	}
	if parsed.Service != "s3" || parsed.Region != "" || parsed.AccountID != "" || parsed.Resource == "" || strings.Contains(parsed.Resource, "/") {
		return "", fmt.Errorf("not an S3 bucket ARN: %q", bucketARN)
	}
	return parsed.Resource, nil
}

// otherFileSystemsUsingBucket returns the IDs of the file systems other than fileSystemID
func otherFileSystemsUsingBucket(fileSystems []s3filestypes.ListFileSystemsDescription, fileSystemID string) []string {
	var others []string
	for _, fs := range fileSystems {
		if id := aws.ToString(fs.FileSystemId); id != fileSystemID {
			others = append(others, id)
		}
	}
	return others
}

// objectVersionBatches returns the object versions and delete markers as batches for DeleteObjects
func objectVersionBatches(versions []s3types.ObjectVersion, markers []s3types.DeleteMarkerEntry) [][]s3types.ObjectIdentifier {
	var objects []s3types.ObjectIdentifier
	for _, v := range versions {
		objects = append(objects, s3types.ObjectIdentifier{Key: v.Key, VersionId: v.VersionId})
	}
	for _, m := range markers {
		objects = append(objects, s3types.ObjectIdentifier{Key: m.Key, VersionId: m.VersionId})
	}
	var batches [][]s3types.ObjectIdentifier
	for start := 0; start < len(objects); start += maxDeleteObjects {
		batches = append(batches, objects[start:min(start+maxDeleteObjects, len(objects))])
	}
	return batches
}

func isNoSuchBucket(err error) bool {
	var noSuchBucket *s3types.NoSuchBucket
	if errors.As(err, &noSuchBucket) {
		return true
	}
	var apiErr smithy.APIError
	return errors.As(err, &apiErr) && apiErr.ErrorCode() == "NoSuchBucket"
}
